package domain_test

import (
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp/proxyprotocol"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// The private listener's wrapper, as the build renders it, run for real: a
// connection that sends no PROXY header is refused from any source (an allow
// list or reject would let a source outside it through as itself, and a
// tailnet address would then reach private hosts).
func TestPrivateListenerRefusesAHeaderlessConnection(t *testing.T) {
	in := privInstall()
	raw, err := domain.Build(in, []domain.TileRoute{{TileID: "t1", Upstreams: []string{"web-r1"}, Domains: []store.Domain{row("wiki.example.com", domain.Extras{})}}}, nil, nil)
	must(t, err)
	var cfg struct {
		Apps struct {
			HTTP struct {
				Servers map[string]struct {
					Wrappers []json.RawMessage `json:"listener_wrappers"`
				} `json:"servers"`
			} `json:"http"`
		} `json:"apps"`
	}
	must(t, json.Unmarshal(raw, &cfg))
	ws := cfg.Apps.HTTP.Servers["private"].Wrappers
	if len(ws) == 0 || !strings.Contains(string(ws[0]), `"proxy_protocol"`) {
		t.Fatalf("wrappers %s", ws)
	}
	var w proxyprotocol.ListenerWrapper
	must(t, json.Unmarshal(ws[0], &w))
	ctx, cancel := caddy.NewContext(caddy.Context{Context: t.Context()})
	defer cancel()
	must(t, w.Provision(ctx))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	defer func() { _ = ln.Close() }()
	pl := w.WrapListener(ln)
	got := make(chan string, 1)
	go func() {
		c, err := pl.Accept()
		if err != nil {
			got <- "refused: " + err.Error()
			return
		}
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		if _, err := c.Read(make([]byte, 5)); err != nil {
			got <- "refused: " + err.Error()
			return
		}
		got <- "served as " + c.RemoteAddr().String()
	}()
	c, err := net.Dial("tcp", ln.Addr().String())
	must(t, err)
	defer func() { _ = c.Close() }()
	_, _ = c.Write([]byte("hello"))
	if r := <-got; !strings.HasPrefix(r, "refused") {
		t.Fatalf("a connection without a PROXY header got through: %s", r)
	}
}
