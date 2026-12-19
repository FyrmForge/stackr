{ config, lib, pkgs, ... }:
let
  dir = "/var/lib/playground/cloudflare";
  pebble = "/var/lib/playground/pebble";
  fake = pkgs.buildGoModule {
    pname = "fake-cloudflare";
    version = "0";
    src = ../fake-cloudflare;
    vendorHash = null;
  };
in
lib.mkIf config.playground.mocks.cloudflare.enable {
  # One-off: an edge certificate for the fake zone, signed by the Pebble API CA.
  systemd.services.cloudflare-certs = {
    wantedBy = [ "multi-user.target" ];
    after = [ "pebble-certs.service" ];
    requires = [ "pebble-certs.service" ];
    path = [ pkgs.openssl ];
    serviceConfig = { Type = "oneshot"; RemainAfterExit = true; };
    script = ''
      mkdir -p ${dir}; cd ${dir}
      [ -f edge.pem ] && exit 0
      openssl req -newkey rsa:2048 -nodes -subj "/CN=cf.test" \
        -keyout edge-key.pem -out edge.csr
      printf 'subjectAltName=DNS:cf.test,DNS:*.cf.test\nbasicConstraints=CA:FALSE\n' > ext.cnf
      openssl x509 -req -in edge.csr -CA ${pebble}/api-root.pem -CAkey ${pebble}/ca-key.pem \
        -CAcreateserial -days 3650 -extfile ext.cnf -out edge.pem
      chmod 644 edge.pem
    '';
  };

  systemd.services.fake-cloudflare = {
    wantedBy = [ "multi-user.target" ];
    after = [ "systemd-networkd.service" "network-online.target" "dnsmasq.service" "cloudflare-certs.service" "pebble.service" ];
    requires = [ "cloudflare-certs.service" ];
    wants = [ "network-online.target" ];
    path = [ pkgs.systemd ];
    serviceConfig = {
      ExecStart = lib.concatStringsSep " " [
        "${fake}/bin/fake-cloudflare"
        "-listen 203.0.113.1:8081 -state ${dir} -zones cf.test,tsdemo.test"
        "-edge 203.0.113.2:443 -cert ${dir}/edge.pem -key ${dir}/edge-key.pem"
        "-roots-url https://acme.stackr.test:15000/roots/0 -roots-ca ${pebble}/api-root.pem"
      ];
      Restart = "on-failure";
      RestartSec = 2;
    };
  };
}
