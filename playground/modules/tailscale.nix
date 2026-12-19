{ config, lib, pkgs, ... }:
let
  dir = "/var/lib/playground/tailscale";
  pebble = "/var/lib/playground/pebble";
  version = "0.28.0";
  # Headscale 0.28.0 from source with one patch: a node may ask (tsnet AdvertiseTags) for the tags its
  # pre-auth key already carries, as Tailscale allows; any other tag is still refused.
  headscale = pkgs.buildGoModule {
    pname = "headscale";
    inherit version;
    src = pkgs.fetchFromGitHub {
      owner = "juanfont";
      repo = "headscale";
      rev = "v${version}";
      hash = "sha256-gR5kOFv4/+87mOhMYjejBMhZlrwYhABZpG0zjIL5vtI=";
    };
    patches = [ ./headscale-allow-key-tags.patch ];
    vendorHash = "sha256-jkeB9XUTEGt58fPOMpE4/e3+JQoMQTgf0RlthVBmfG0=";
    subPackages = [ "cmd/headscale" ];
    env.CGO_ENABLED = "0";
    doCheck = false;
  };
  fake = pkgs.buildGoModule {
    pname = "fake-tailscale";
    version = "0";
    src = ../fake-tailscale;
    vendorHash = null;
  };
  # The fake adds dns.nameservers.split and writes the result to ${dir}/config.json.
  base = pkgs.writeText "headscale-base.json" (builtins.toJSON {
    server_url = "https://headscale.stackr.test";
    listen_addr = "203.0.113.3:443";
    tls_cert_path = "${dir}/headscale.pem";
    tls_key_path = "${dir}/headscale-key.pem";
    noise.private_key_path = "${dir}/noise.key";
    prefixes = { v4 = "100.64.0.0/10"; v6 = "fd7a:115c:a1e0::/48"; };
    derp = {
      server = {
        enabled = true;
        region_id = 999;
        region_code = "dev";
        region_name = "playground";
        stun_listen_addr = "203.0.113.3:3478";
        private_key_path = "${dir}/derp.key";
        ipv4 = "203.0.113.3";
        automatically_add_embedded_derp_region = true;
      };
      urls = [ ];
      paths = [ ];
    };
    database = { type = "sqlite"; sqlite.path = "${dir}/db.sqlite"; };
    unix_socket = "/run/headscale/headscale.sock";
    dns = {
      magic_dns = true;
      base_domain = "tailnet.test";
      override_local_dns = true; # a userspace client has no OS resolver to fall back to
      nameservers.global = [ "203.0.113.1" ];
      extra_records_path = "${dir}/extra-records.json";
    };
  });
  fakeFlags = "-state ${dir} -base ${base} -config ${dir}/config.json";
in
lib.mkIf config.playground.mocks.tailscale.enable {
  # One-off: a headscale.stackr.test certificate signed by the Pebble API CA.
  systemd.services.headscale-certs = {
    wantedBy = [ "multi-user.target" ];
    after = [ "pebble-certs.service" ];
    requires = [ "pebble-certs.service" ];
    path = [ pkgs.openssl ];
    serviceConfig = { Type = "oneshot"; RemainAfterExit = true; };
    script = ''
      mkdir -p ${dir}; cd ${dir}
      [ -f headscale.pem ] || {
        openssl req -newkey rsa:2048 -nodes -subj "/CN=headscale.stackr.test" \
          -keyout headscale-key.pem -out headscale.csr
        printf 'subjectAltName=DNS:headscale.stackr.test,IP:203.0.113.3\nbasicConstraints=CA:FALSE\n' > ext.cnf
        openssl x509 -req -in headscale.csr -CA ${pebble}/api-root.pem -CAkey ${pebble}/ca-key.pem \
          -CAcreateserial -days 3650 -extfile ext.cnf -out headscale.pem
        chmod 644 headscale.pem headscale-key.pem
      }
      [ -f extra-records.json ] || echo '[]' > extra-records.json
    '';
  };

  # The config Headscale runs with, so it exists before Headscale and the fake start.
  systemd.services.headscale-config = {
    wantedBy = [ "multi-user.target" ];
    after = [ "headscale-certs.service" ];
    requires = [ "headscale-certs.service" ];
    serviceConfig = { Type = "oneshot"; RemainAfterExit = true; };
    script = "${fake}/bin/fake-tailscale -init ${fakeFlags}";
  };

  systemd.services.headscale = {
    wantedBy = [ "multi-user.target" ];
    after = [ "systemd-networkd.service" "network-online.target" "headscale-config.service" "dnsmasq.service" ];
    requires = [ "headscale-config.service" ];
    wants = [ "network-online.target" ];
    serviceConfig = {
      ExecStart = "${headscale}/bin/headscale -c ${dir}/config.json serve";
      RuntimeDirectory = "headscale";
      Restart = "on-failure";
      RestartSec = 2;
    };
  };

  systemd.services.fake-tailscale = {
    wantedBy = [ "multi-user.target" ];
    after = [ "systemd-networkd.service" "network-online.target" "headscale-config.service" ];
    requires = [ "headscale-config.service" ];
    wants = [ "network-online.target" ];
    path = [ pkgs.systemd ];
    serviceConfig = {
      ExecStart = "${fake}/bin/fake-tailscale -listen 203.0.113.1:8082 ${fakeFlags} -headscale-cmd '${headscale}/bin/headscale -c ${dir}/config.json'";
      Restart = "on-failure";
      RestartSec = 2;
    };
  };
}
