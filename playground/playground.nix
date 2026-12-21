# The only file you edit. Toggles for the playground VM.
{
  imports = [ ./modules/tailscale.nix ];

  playground = {
    mocks.s3.enable = true;
    mocks.shares.enable = true;
    mocks.namecheap.enable = true;
    mocks.cloudflare.enable = true;
    mocks.tailscale.enable = true;
    mocks.github.enable = true;
    mocks.connectorRegistry.enable = true;
    ext.latencyMs = 80;
  };
}
