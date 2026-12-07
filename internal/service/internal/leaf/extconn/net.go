package extconn

import (
	"fmt"
	"net/netip"
)

// APIPort is where a node listens for its connectors, on the gateway
// address of each connector's own network.
const APIPort = 7411

// Gateway is the address of the bridge of subnet: its first usable address.
// Stackr asks for it when it makes the network (docker.WithFirstGateway),
// and refuses a network that has another one.
func Gateway(subnet string) (netip.Addr, error) {
	p, err := netip.ParsePrefix(subnet)
	if err != nil || !p.Addr().Is4() || p.Bits() > 29 {
		return netip.Addr{}, fmt.Errorf("extconn: %q is not a usable network", subnet)
	}
	return p.Masked().Addr().Next(), nil
}
