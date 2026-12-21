{ lib, ... }:
{
  options.playground = {
    mocks.s3.enable = lib.mkEnableOption "rustfs S3 mock";
    mocks.shares.enable = lib.mkEnableOption "NFS and Samba share mocks";
    mocks.namecheap.enable = lib.mkEnableOption "fake Namecheap API";
    mocks.cloudflare.enable = lib.mkEnableOption "fake Cloudflare API and edge";
    mocks.github.enable = lib.mkEnableOption "fake GitHub (API, git, webhooks)";
    mocks.tailscale.enable = lib.mkEnableOption "fake Tailscale API and Headscale";
    mocks.connectorRegistry.enable = lib.mkEnableOption "image registry for the example connector";
    ext.latencyMs = lib.mkOption { type = lib.types.ints.unsigned; default = 80; };
  };
}
