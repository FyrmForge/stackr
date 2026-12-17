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
	"sync/atomic"
	"time"
)

// TunnelHeader is on every answer of the CONNECT route. An older agent
// passes a CONNECT to the Docker socket, so the controller reads a missing
// header as "agent too old", whatever the status.
const TunnelHeader = "X-Stackr-Tunnel"

const labelSystem = "stackr.system" // docker.LabelSystem

// The dial limit is shared by the container's addresses. Variables so tests
// can shrink them.
var tunnelDialTimeout = 5 * time.Second

// A write that stalls for tunnelStall, checked every tunnelStallTick, may end
// a tunnel whose panel is gone (TunnelConfig can shrink them for tests).
const (
	tunnelStall     = 30 * time.Second
	tunnelStallTick = 5 * time.Second
)

// containerIDRe is the full id Docker prints: a name or a prefix never matches.
var containerIDRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// TunnelConfig is for tests: a zero value is the real route.
type TunnelConfig struct {
	Dial      func(ctx context.Context, addr netip.AddrPort) (net.Conn, error) // nil = tcp
	Stall     time.Duration                                                    // 0 = tunnelStall
	StallTick time.Duration                                                    // 0 = tunnelStallTick
}

// tunnelTarget checks a CONNECT authority "<container id>:<port>".
func tunnelTarget(authority string) (id string, port int, ok bool) {
	id, ps, err := net.SplitHostPort(authority)
	port, perr := strconv.Atoi(ps)
	if err != nil || perr != nil || !containerIDRe.MatchString(id) || port < 1 || port > 65535 || strconv.Itoa(port) != ps {
		return "", 0, false
	}
	return id, port, true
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
// the container is one of stackr's running tile containers; 503 when Docker
// could not be asked.
func (s *Server) inspect(ctx context.Context, id string) (c inspected, code int) {
	req, err := http.NewRequestWithContext(ctx, "GET", "http://local/containers/"+id+"/json", nil)
	if err != nil {
		return c, http.StatusServiceUnavailable
	}
	resp, err := s.docker.Do(req)
	if err != nil {
		return c, http.StatusServiceUnavailable
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return c, http.StatusNotFound
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&c) != nil {
		return c, http.StatusServiceUnavailable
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
		// loopback-only services. Whoever may forward here may also open a
		// shell on that same network, so any port of the mesh address is fine.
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
	id, port, ok := tunnelTarget(r.Host)
	if !ok {
		http.Error(w, "refused", http.StatusForbidden)
		return
	}
	c, code := s.inspect(r.Context(), id)
	if code != 0 {
		http.Error(w, "refused", code)
		return
	}
	dial := s.cfg.Tunnel.Dial
	if dial == nil {
		d := &net.Dialer{KeepAlive: 15 * time.Second}
		dial = func(ctx context.Context, ap netip.AddrPort) (net.Conn, error) {
			return d.DialContext(ctx, "tcp", ap.String())
		}
	}
	var out net.Conn
	var at netip.Addr
	as := s.tunnelAddrs(c)
	end := time.Now().Add(tunnelDialTimeout)
	for i, a := range as { // each address gets what is left, divided by the addresses left
		ctx, cancel := context.WithTimeout(r.Context(), time.Until(end)/time.Duration(len(as)-i))
		o, err := dial(ctx, netip.AddrPortFrom(a, uint16(port)))
		cancel()
		if err == nil {
			out, at = o, a
			break
		}
	}
	if out == nil {
		http.Error(w, "unreachable", http.StatusBadGateway)
		return
	}
	// The address may have been given to another container while we dialled:
	// it must still be this running container's.
	c, code = s.inspect(r.Context(), id)
	if code == 0 && !slices.Contains(s.tunnelAddrs(c), at) {
		code = http.StatusNotFound
	}
	if code != 0 {
		_ = out.Close()
		http.Error(w, "refused", code)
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
	stall, tick := s.cfg.Tunnel.Stall, s.cfg.Tunnel.StallTick
	if stall == 0 {
		stall = tunnelStall
	}
	if tick == 0 {
		tick = tunnelStallTick
	}
	pipeWith(s.ctx, in, rw, out, stall, tick)
}

// stallWriter notes when the write in flight started.
type stallWriter struct {
	w     io.Writer
	since atomic.Int64 // unix nanos of the write in flight, 0 = none
}

func (s *stallWriter) Write(p []byte) (int, error) {
	s.since.Store(time.Now().UnixNano())
	defer s.since.Store(0)
	return s.w.Write(p)
}

func (s *stallWriter) stalled(d time.Duration) bool {
	t := s.since.Load()
	return t != 0 && time.Since(time.Unix(0, t)) > d
}

// pipe copies both ways. An end (EOF) of one side is passed on as a
// half-close and the other direction runs on until it ends too; an error
// closes both. There is no idle limit: a silent psql session or a paused
// pager must live. Dead peers are found by TCP keepalive, and a container
// that takes nothing for over tunnelStall while the panel is gone by the TCP
// state is cut. Both conns are closed and every goroutine is done on return.
func pipe(ctx context.Context, in net.Conn, inR io.Reader, out net.Conn) {
	pipeWith(ctx, in, inR, out, tunnelStall, tunnelStallTick)
}

func pipeWith(ctx context.Context, in net.Conn, inR io.Reader, out net.Conn, stall, tick time.Duration) {
	var once sync.Once
	stop := func() { once.Do(func() { _ = in.Close(); _ = out.Close() }) }
	defer context.AfterFunc(ctx, stop)()
	var bg, cp sync.WaitGroup
	done := make(chan struct{})
	tw := &stallWriter{w: out}
	// The panel left while a write to the container is stuck: no read of `in`
	// is pending to notice, and the write never ends. Only both together cut
	// it: a paused container with a living panel, or a panel that uploaded
	// everything and left while the container still drains, must go on. The
	// watcher times one write (16 KB at most), and a container that takes
	// anything within the limit normally finishes it; so an upload whose
	// client has left is cut when the container takes nothing for over the
	// limit. It sees the panel gone only once the kernel resets the conn (see
	// peerGone).
	bg.Go(func() {
		t := time.NewTicker(tick)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				if tw.stalled(stall) && peerGone(in) {
					stop()
					return
				}
			case <-done:
				return
			}
		}
	})
	cp.Go(func() { // inR holds what the server read ahead of the hijack
		if !half(out, tw, inR) {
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
		if !half(in, in, out) {
			stop()
		}
	})
	cp.Wait()
	stop()
	close(done)
	bg.Wait()
}

// half copies src to w until src ends, then half-closes dst (the conn w
// writes to). False: an error, or dst cannot be half-closed.
func half(dst net.Conn, w io.Writer, src io.Reader) bool {
	// Only the Reader is passed: a bufio.Reader's WriteTo would copy in its
	// 4 KB buffer, while a Read with a big buffer bypasses it once it is
	// empty. A TLS Read gives one record, 16 KB at most, so that is the size
	// of the writes to the container.
	if _, err := io.Copy(w, struct{ io.Reader }{src}); err != nil {
		return false
	}
	cw, ok := dst.(interface{ CloseWrite() error })
	return ok && cw.CloseWrite() == nil
}
