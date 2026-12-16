{ ... }:
{
  services.dnsmasq = {
    enable = true;
    resolveLocalQueries = true;
    settings = {
      interface = [ "lo" "lan0" "wan0" ];
      bind-interfaces = true;
      no-resolv = false;
      address = "/stackr.test/203.0.113.1";
      host-record = [
        "ns.cf.test,203.0.113.1"
        "ns.tsdemo.test,203.0.113.1"
        "headscale.stackr.test,203.0.113.3"
      ];
      # SOA and NS so certmagic can find the zone for DNS-01 (stackr.test and the fake Cloudflare zones cf.test and tsdemo.test)
      dns-rr = [
        "stackr.test,6,026e7306737461636b720474657374000a686f73746d617374657206737461636b720474657374000000000100000e1000000258000151800000003c"
        "stackr.test,2,026e7306737461636b72047465737400"
        "cf.test,6,026e730263660474657374000a686f73746d61737465720263660474657374000000000100000e1000000258000151800000003c"
        "cf.test,2,026e73026366047465737400"
        "tsdemo.test,6,026e7306747364656d6f0474657374000a686f73746d617374657206747364656d6f0474657374000000000100000e1000000258000151800000003c"
        "tsdemo.test,2,026e7306747364656d6f047465737400"
      ];
      conf-file = [
        "/var/lib/playground/namecheap/dnsmasq.conf"
        "/var/lib/playground/cloudflare/dnsmasq.conf"
        "/var/lib/playground/dns.conf"
      ];
    };
  };
  # fake Namecheap and Cloudflare restart dnsmasq on every record write; bursts must not trip the start limit
  systemd.services.dnsmasq.startLimitIntervalSec = 0;
  systemd.tmpfiles.rules = [
    "d /var/lib/playground/namecheap 0755 root root -"
    "f /var/lib/playground/namecheap/dnsmasq.conf 0644 root root -"
    "d /var/lib/playground/cloudflare 0755 root root -"
    "f /var/lib/playground/cloudflare/dnsmasq.conf 0644 root root -"
    "f /var/lib/playground/dns.conf 0644 root root -"
  ];
}
