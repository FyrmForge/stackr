package worker

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/FyrmForge/stackr/internal/pubip"
)

// TunnelHeader is on every answer of the CONNECT route. An older agent
// passes a CONNECT to the Docker socket, so the controller reads a missing
// header as "agent too old", whatever the status.
const TunnelHeader = "X-Stackr-Tunnel"

// TunnelHosts are the only hosts a tunnel goes to, port 443 only. They are
// fixed here, on the agent: the caller's word is never taken.
var TunnelHosts = []string{"api.namecheap.com", "api.cloudflare.com"}

const (
	tunnelPort        = "443"
	tunnelDialTimeout = 10 * time.Second
	tunnelIdle        = 2 * time.Minute
)

// TunnelConfig is for tests: a zero value is the real route.
type TunnelConfig struct {
	Hosts   []string                                                         // nil = TunnelHosts
	Resolve func(ctx context.Context, host string) ([]netip.Addr, error)     // nil = the system resolver
	Dial    func(ctx context.Context, addr netip.AddrPort) (net.Conn, error) // nil = tcp
}

// tunnelTarget checks a CONNECT authority and returns the host to dial. The
// answer is the status to send when it is refused.
func (s *Server) tunnelTarget(authority string) (string, int) {
	host, port, err := net.SplitHostPort(authority)
	if err != nil || port != tunnelPort {
		return "", http.StatusForbidden
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if _, err := netip.ParseAddr(host); err == nil { // an IP literal, either family
		return "", http.StatusForbidden
	}
	hosts := s.cfg.Tunnel.Hosts
	if hosts == nil {
		hosts = TunnelHosts
	}
	for _, h := range hosts {
		if h == host {
			return host, 0
		}
	}
	return "", http.StatusForbidden
}

// tunnelAddrs resolves host once and refuses unless every address is a
// public unicast one: a name with one private answer is a rebinding try.
func (s *Server) tunnelAddrs(ctx context.Context, host string) ([]netip.Addr, error) {
	resolve := s.cfg.Tunnel.Resolve
	if resolve == nil {
		resolve = func(ctx context.Context, h string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", h)
		}
	}
	as, err := resolve(ctx, host)
	if err != nil || len(as) == 0 {
		return nil, errors.New("not resolved")
	}
	for _, a := range as {
		if !pubip.Public(a) {
			return nil, errTunnelPrivate
		}
	}
	return as, nil
}

var errTunnelPrivate = errors.New("not a public address")

// tunnel is the CONNECT route: it dials an allowed API host and then copies
// bytes both ways. The caller speaks TLS to the host through it, so the
// agent only ever sees ciphertext.
func (s *Server) tunnel(w http.ResponseWriter, r *http.Request) {
	w.Header().Set(TunnelHeader, "1")
	host, code := s.tunnelTarget(r.Host)
	if code != 0 {
		http.Error(w, "refused", code)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), tunnelDialTimeout)
	defer cancel()
	as, err := s.tunnelAddrs(ctx, host)
	if errors.Is(err, errTunnelPrivate) {
		http.Error(w, "refused", http.StatusForbidden)
		return
	}
	if err != nil {
		http.Error(w, "unreachable", http.StatusBadGateway)
		return
	}
	dial := s.cfg.Tunnel.Dial
	if dial == nil {
		d := &net.Dialer{}
		dial = func(ctx context.Context, ap netip.AddrPort) (net.Conn, error) {
			return d.DialContext(ctx, "tcp", ap.String())
		}
	}
	var out net.Conn
	for _, a := range as { // the checked addresses, no second lookup
		if out, err = dial(ctx, netip.AddrPortFrom(a.Unmap(), 443)); err == nil {
			break
		}
	}
	if out == nil {
		http.Error(w, "unreachable", http.StatusBadGateway)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		_ = out.Close()
		http.Error(w, "no hijack", http.StatusInternalServerError)
		return
	}
	in, rw, err := hj.Hijack()
	if err != nil {
		_ = out.Close()
		return
	}
	_, err = io.WriteString(in, "HTTP/1.1 200 Connection Established\r\n"+VersionHeader+": "+APIVersion+"\r\n"+TunnelHeader+": 1\r\n\r\n")
	if err != nil {
		_ = in.Close()
		_ = out.Close()
		return
	}
	pipe(s.ctx, in, rw, out)
}

// pipe copies both ways until either side ends, the idle limit passes or
// ctx ends; both conns are closed and both copies are done on return.
// ponytail: one idle limit for both directions; split them if a long silent
// upload ever needs more.
func pipe(ctx context.Context, in net.Conn, inR io.Reader, out net.Conn) {
	var once sync.Once
	stop := func() { once.Do(func() { _ = in.Close(); _ = out.Close() }) }
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			stop()
		case <-done:
		}
	}()
	var wg sync.WaitGroup
	cp := func(dst net.Conn, src io.Reader, srcConn net.Conn) {
		defer wg.Done()
		defer stop()
		buf := make([]byte, 32<<10)
		for {
			_ = srcConn.SetReadDeadline(time.Now().Add(tunnelIdle))
			n, err := src.Read(buf)
			if n > 0 {
				_ = dst.SetWriteDeadline(time.Now().Add(tunnelIdle))
				if _, werr := dst.Write(buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}
	wg.Add(2)
	go cp(out, inR, in) // inR holds what the server read ahead of the hijack
	go cp(in, out, out)
	wg.Wait()
}
