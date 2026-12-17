package worker

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"time"
)

// TunnelHeader is on every answer of the CONNECT route. An older agent
// passes a CONNECT to the Docker socket, so the controller reads a missing
// header as "agent too old", whatever the status.
const TunnelHeader = "X-Stackr-Tunnel"

const (
	tunnelDialTimeout = 5 * time.Second
	labelSystem       = "stackr.system" // docker.LabelSystem
)

// containerIDRe is the full id Docker prints: a name or a prefix never matches.
var containerIDRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// TunnelConfig is for tests: a zero value is the real route.
type TunnelConfig struct {
	Dial func(ctx context.Context, addr netip.AddrPort) (net.Conn, error) // nil = tcp
}

// tunnelTarget checks a CONNECT authority "<container id>:<port>". The answer
// is the status to send when it is refused.
func tunnelTarget(authority string) (id string, port, code int) {
	id, ps, err := net.SplitHostPort(authority)
	port, perr := strconv.Atoi(ps)
	if err != nil || perr != nil || !containerIDRe.MatchString(id) || port < 1 || port > 65535 || strconv.Itoa(port) != ps {
		return "", 0, http.StatusForbidden
	}
	return id, port, 0
}

type inspected struct {
	ID    string `json:"Id"`
	State struct {
		Running bool
	}
	Config struct {
		Labels map[string]string
	}
	HostConfig struct {
		NetworkMode string
	}
	NetworkSettings struct {
		Networks map[string]struct{ IPAddress string }
	}
}

// inspect asks the local Docker about one container. The status is 0 when
// the container is one of stackr's running tile containers.
func (s *Server) inspect(ctx context.Context, id string) (c inspected, code int) {
	hc := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", s.cfg.DockerSock)
		}}}
	defer hc.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, "GET", "http://local/containers/"+id+"/json", nil)
	if err != nil {
		return c, http.StatusBadGateway
	}
	resp, err := hc.Do(req)
	if err != nil {
		return c, http.StatusBadGateway
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return c, http.StatusNotFound
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&c) != nil {
		return c, http.StatusBadGateway
	}
	l := c.Config.Labels
	if c.ID != id || l[labelTile] == "" || l[labelSystem] != "" || l[LabelConnector] != "" {
		return c, http.StatusForbidden
	}
	if !c.State.Running {
		return c, http.StatusNotFound
	}
	return c, 0
}

// addrs are the addresses to try for the container, in order.
func (s *Server) tunnelAddrs(c inspected) []netip.Addr {
	if c.HostConfig.NetworkMode == "host" {
		// A host-network tile shares the node's network: the mesh address
		// reaches what listens on all addresses, and not the node's
		// loopback-only services.
		host, _, err := net.SplitHostPort(s.cfg.Addr)
		a, perr := netip.ParseAddr(host)
		if err != nil || perr != nil || a.IsLoopback() || a.IsUnspecified() {
			return nil
		}
		return []netip.Addr{a}
	}
	nets := c.NetworkSettings.Networks
	var as []netip.Addr
	for _, name := range slices.Sorted(maps.Keys(nets)) {
		if a, err := netip.ParseAddr(nets[name].IPAddress); err == nil && connectorAddrOK(a) {
			as = append(as, a)
		}
	}
	return as
}

// tunnel is the CONNECT route: it dials a port of one of stackr's running
// tile containers on this node and then copies bytes both ways. Only the
// container id and port come from the caller; the address is the container's.
func (s *Server) tunnel(w http.ResponseWriter, r *http.Request) {
	w.Header().Set(TunnelHeader, "1")
	id, port, code := tunnelTarget(r.Host)
	if code != 0 {
		http.Error(w, "refused", code)
		return
	}
	c, code := s.inspect(r.Context(), id)
	if code != 0 {
		http.Error(w, "refused", code)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), tunnelDialTimeout)
	defer cancel()
	dial := s.cfg.Tunnel.Dial
	if dial == nil {
		d := &net.Dialer{KeepAlive: 15 * time.Second}
		dial = func(ctx context.Context, ap netip.AddrPort) (net.Conn, error) {
			return d.DialContext(ctx, "tcp", ap.String())
		}
	}
	var out net.Conn
	for _, a := range s.tunnelAddrs(c) {
		var err error
		if out, err = dial(ctx, netip.AddrPortFrom(a, uint16(port))); err == nil {
			break
		}
		out = nil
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
	// No deadline may be left over from the header read: a stream is silent for hours.
	_ = in.SetDeadline(time.Time{})
	_, err = io.WriteString(in, "HTTP/1.1 200 Connection Established\r\n"+VersionHeader+": "+APIVersion+"\r\n"+TunnelHeader+": 1\r\n\r\n")
	if err != nil {
		_ = in.Close()
		_ = out.Close()
		return
	}
	pipe(s.ctx, in, rw, out)
}

// pipe copies both ways. An end (EOF) of one side is passed on as a
// half-close and the other direction runs on until it ends too; an error
// closes both. There is no idle limit: a silent psql session or a paused
// pager must live. Dead peers are found by TCP keepalive. Both conns are
// closed and every goroutine is done on return.
func pipe(ctx context.Context, in net.Conn, inR io.Reader, out net.Conn) {
	var once sync.Once
	stop := func() { once.Do(func() { _ = in.Close(); _ = out.Close() }) }
	done := make(chan struct{})
	var bg, cp sync.WaitGroup
	bg.Go(func() {
		select {
		case <-ctx.Done():
			stop()
		case <-done:
		}
	})
	cp.Go(func() { // inR holds what the server read ahead of the hijack
		if !half(out, inR) {
			stop()
			return
		}
		// The panel said it is done writing (close_notify), so nobody reads
		// `in` any more. If it then dies or closes, and the container stays
		// silent, only the bare TCP conn under TLS tells: keep reading it.
		if tc, ok := in.(*tls.Conn); ok {
			bg.Go(func() {
				_, _ = io.Copy(io.Discard, tc.NetConn())
				stop()
			})
		}
	})
	cp.Go(func() {
		if !half(in, out) {
			stop()
		}
	})
	cp.Wait()
	stop()
	close(done)
	bg.Wait()
}

// half copies src to dst until src ends, then half-closes dst. False: an
// error, or dst cannot be half-closed.
func half(dst net.Conn, src io.Reader) bool {
	if _, err := io.Copy(dst, src); err != nil {
		return false
	}
	cw, ok := dst.(interface{ CloseWrite() error })
	return ok && cw.CloseWrite() == nil
}
