{ config, lib, pkgs, ... }:
let
  dir = "/var/lib/playground/connreg";
  pebble = "/var/lib/playground/pebble";
in
lib.mkIf config.playground.mocks.connectorRegistry.enable {
  # An image registry for the example connector, at 203.0.113.1:5002 over https. The panel
  # only reads public addresses over https, and 203.0.113.1 counts as public to it.
  virtualisation.podman.enable = true;
  virtualisation.oci-containers.backend = "podman";
  virtualisation.oci-containers.containers.connreg = {
    image = "docker.io/library/registry:2.8.3";
    ports = [ "5002:5000" ];
    volumes = [ "${dir}/data:/var/lib/registry" "${dir}/certs:/certs:ro" ];
    environment = {
      REGISTRY_HTTP_TLS_CERTIFICATE = "/certs/registry.pem";
      REGISTRY_HTTP_TLS_KEY = "/certs/registry-key.pem";
    };
  };

  # One-off: a certificate for 203.0.113.1, signed by the Pebble API CA.
  systemd.services.connreg-certs = {
    wantedBy = [ "podman-connreg.service" ];
    before = [ "podman-connreg.service" ];
    after = [ "pebble-certs.service" ];
    requires = [ "pebble-certs.service" ];
    path = [ pkgs.openssl ];
    serviceConfig = { Type = "oneshot"; RemainAfterExit = true; };
    script = ''
      mkdir -p ${dir}/certs ${dir}/data; cd ${dir}/certs
      [ -f registry.pem ] && exit 0
      openssl req -newkey rsa:2048 -nodes -subj "/CN=connreg" \
        -keyout registry-key.pem -out registry.csr
      printf 'subjectAltName=IP:203.0.113.1\nbasicConstraints=CA:FALSE\n' > ext.cnf
      openssl x509 -req -in registry.csr -CA ${pebble}/api-root.pem -CAkey ${pebble}/ca-key.pem \
        -CAcreateserial -days 3650 -extfile ext.cnf -out registry.pem
      chmod 644 registry.pem registry-key.pem
    '';
  };
}
