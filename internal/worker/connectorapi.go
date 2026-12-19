package worker

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/FyrmForge/stackr/internal/clusterca"
)

// The connector API path: an installed connector calls stackr on the gateway
// address of its own network, port ConnectorAPIPort. The process of its node
// listens there (APISet): on the controller the panel hands the call to the
// handler, on a worker `stackrd worker` forwards it to the controller's mesh
// listener under the node certificate. The mesh listener takes the node from
// the certificate and trusts the two headers below only after that check.
const (
	// ConnectorAPIPort is extconn.APIPort: the port of every connector
	// network's gateway.
	ConnectorAPIPort = 7411
	// ConnectorAPIPrefix is the mesh listener's path prefix for a worker's
	// forwarded connector call: the prefix, then the call's own /v1/ path.
	ConnectorAPIPrefix = "/stackr/v1/connector-api"
	// HeaderInstall carries the install id of the network the call arrived
	// on; HeaderSource the connector's address on it.
	HeaderInstall = "X-Stackr-Install"
	HeaderSource  = "X-Stackr-Source"

	// APIMaxBody caps a request body; APIMaxConns the open connections of one
	// network's listener.
	APIMaxBody  = 1 << 20
	APIMaxConns = 128

	apiMaxAnswer = 8 << 20
)

// APIEvery is how often an APISet looks at the networks again.
var APIEvery = 5 * time.Second

// APINet is one install's network on this node.
type APINet struct {
	Install string
	Subnet  netip.Prefix
	Gateway netip.Addr
}

// ok says the network is one a listener may be put on: an IPv4 gateway inside
// its own subnet, never the unspecified address.
func (n APINet) ok() bool {
	return n.Install != "" && n.Subnet.IsValid() && n.Gateway.Is4() && !n.Gateway.IsUnspecified() && n.Subnet.Contains(n.Gateway)
}

// APISet keeps one HTTP listener per network of Find, on the gateway address
// and Port only. A listener appears when its network does, goes when it goes,
// and is tried again on the next look when its bind failed (the bridge is not
// up yet; the failure is logged once per install and error text). A listener drops any connection from outside its network's subnet
// at accept.
type APISet struct {
	Port    int // 0 only in tests: the system picks
	Find    func(ctx context.Context) ([]APINet, error)
	Handler func(APINet) http.Handler
	// Listen is the bind; nil is TCP. Tests swap it.
	Listen func(addr string) (net.Listener, error)

	mu     sync.Mutex
	live   map[APINet]*apiListener
	failed map[string]string // install -> the bind error already logged
}

type apiListener struct {
	srv  *http.Server
	addr string
}

// Run keeps the listeners until ctx ends, then closes them.
func (a *APISet) Run(ctx context.Context) {
	t := time.NewTicker(APIEvery)
	defer t.Stop()
	for {
		a.Sync(ctx)
		select {
		case <-ctx.Done():
			a.closeAll()
			return
		case <-t.C:
		}
	}
}

// Sync brings the listeners in line with Find once. It holds the lock across
// Find, so a look made before a network existed can never close the listener
// a later look bound for it.
func (a *APISet) Sync(ctx context.Context) {
	a.mu.Lock()
	defer a.mu.Unlock()
	nets, err := a.Find(ctx)
	if err != nil {
		slog.Warn("connector api: networks unknown", "err", err)
		return // keep what is bound: a failed look is not a removal
	}
	want := map[APINet]bool{}
	for _, n := range nets {
		if n.ok() {
			want[n] = true
		}
	}
	for n, l := range a.live {
		if !want[n] {
			_ = l.srv.Close()
			delete(a.live, n)
		}
	}
	for id := range a.failed {
		if !slices.ContainsFunc(nets, func(n APINet) bool { return n.Install == id }) {
			delete(a.failed, id)
		}
	}
	if a.live == nil {
		a.live = map[APINet]*apiListener{}
	}
	for n := range want {
		if a.live[n] != nil {
			continue
		}
		l, err := a.bind(n)
		if err == nil {
			a.live[n] = l
			delete(a.failed, n.Install)
			continue
		}
		// Once per install and error text, not every look: the bridge may
		// simply not be up yet, but a gateway that is not on this host stays
		// failed and the connector can then not reach stackr.
		if a.failed[n.Install] != err.Error() {
			if a.failed == nil {
				a.failed = map[string]string{}
			}
			a.failed[n.Install] = err.Error()
			slog.Warn("connector api: could not listen for a connector", "install", n.Install, "addr", n.Gateway.String(), "err", err)
		}
	}
}

func (a *APISet) bind(n APINet) (*apiListener, error) {
	addr := net.JoinHostPort(n.Gateway.String(), strconv.Itoa(a.Port))
	listen := a.Listen
	if listen == nil {
		listen = func(addr string) (net.Listener, error) { return net.Listen("tcp4", addr) }
	}
	ln, err := listen(addr)
	if err != nil {
		return nil, err
	}
	srv := &http.Server{
		Handler:           a.Handler(n),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      35 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    8 << 10,
	}
	go func() {
		_ = srv.Serve(&subnetListener{Listener: ln, subnet: n.Subnet, sem: make(chan struct{}, APIMaxConns)})
	}()
	return &apiListener{srv: srv, addr: ln.Addr().String()}, nil
}

// Addr is where the listener of install id is bound.
func (a *APISet) Addr(id string) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for n, l := range a.live {
		if n.Install == id {
			return l.addr, true
		}
	}
	return "", false
}

func (a *APISet) closeAll() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for n, l := range a.live {
		_ = l.srv.Close()
		delete(a.live, n)
	}
}

// subnetListener closes at once a connection from outside the subnet, and
// one over the connection cap.
type subnetListener struct {
	net.Listener
	subnet netip.Prefix
	sem    chan struct{}
}

type semConn struct {
	net.Conn
	once sync.Once
	sem  chan struct{}
}

func (c *semConn) Close() error {
	c.once.Do(func() { <-c.sem })
	return c.Conn.Close()
}

func (l *subnetListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		ap, perr := netip.ParseAddrPort(c.RemoteAddr().String())
		if perr != nil || !l.subnet.Contains(ap.Addr().Unmap()) {
			_ = c.Close()
			continue
		}
		select {
		case l.sem <- struct{}{}:
			return &semConn{Conn: c, sem: l.sem}, nil
		default:
			_ = c.Close()
		}
	}
}

// connectorNets are the connector networks of this node, read from Docker:
// the ones that carry the install label and are named for it. Their subnet
// is the network's own and the gateway is the one Docker reports for it (the
// subnet's first usable address when none is reported). Nothing is stored, so a restart
// of the worker finds them again by itself.
func (s *Server) connectorNets(ctx context.Context) ([]APINet, error) {
	hc := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", s.cfg.DockerSock)
		}}}
	defer hc.CloseIdleConnections()
	f := `{"label":["` + LabelConnector + `"]}`
	req, err := http.NewRequestWithContext(ctx, "GET", "http://local/networks?filters="+url.QueryEscape(f), nil)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	var ns []struct {
		Name   string
		Labels map[string]string
		IPAM   struct {
			Config []struct{ Subnet, Gateway string }
		}
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&ns); err != nil {
		return nil, err
	}
	var out []APINet
	for _, n := range ns {
		id := n.Labels[LabelConnector]
		if !installIDRe.MatchString(id) || n.Name != ConnectorNetwork(id) {
			continue
		}
		for _, c := range n.IPAM.Config {
			p, err := netip.ParsePrefix(c.Subnet)
			if err != nil || !p.Addr().Is4() || p.Bits() > 29 || !connectorAddrOK(p.Addr()) {
				continue
			}
			p = p.Masked()
			gw := p.Addr().Next()
			if g, err := netip.ParseAddr(c.Gateway); err == nil && p.Contains(g) {
				gw = g
			}
			out = append(out, APINet{Install: id, Subnet: p, Gateway: gw})
			break
		}
	}
	return out, nil
}

// ConnectorForward is the handler of one network's listener on a worker: the
// call goes to the controller's mesh listener over mTLS with the node
// certificate. Only the method, the path under /v1/, the query, the
// Authorization and Content-Type headers and the body are sent on, and two
// headers of ours: the install of the network the call arrived on and the
// connector's address. Whatever else the connector sent, those two names
// included, is dropped.
func (s *Server) ConnectorForward(n APINet) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if !strings.HasPrefix(path, "/v1/") || !ValidConnectorPath(path) {
			http.NotFound(w, r)
			return
		}
		switch r.Method {
		case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete:
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		src, err := netip.ParseAddrPort(r.RemoteAddr)
		if err != nil || !n.Subnet.Contains(src.Addr().Unmap()) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, APIMaxBody))
		if err != nil {
			http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
			return
		}
		base := strings.TrimRight(cmp.Or(s.cfg.MeshURL, s.controllerURL()), "/")
		if base == "" {
			http.Error(w, "no controller address known yet", http.StatusServiceUnavailable)
			return
		}
		u := base + ConnectorAPIPrefix + path
		if r.URL.RawQuery != "" {
			u += "?" + r.URL.RawQuery
		}
		req, err := http.NewRequestWithContext(r.Context(), r.Method, u, bytes.NewReader(body))
		if err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		for _, h := range []string{"Authorization", "Content-Type"} {
			if v := r.Header.Get(h); v != "" {
				req.Header.Set(h, v)
			}
		}
		req.Header.Set(HeaderInstall, n.Install)
		req.Header.Set(HeaderSource, src.Addr().Unmap().String())
		resp, err := s.apiHTTP().Do(req)
		if err != nil {
			slog.Warn("worker: connector call to the controller", "err", err)
			http.Error(w, "the controller did not answer", http.StatusBadGateway)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		for _, h := range []string{"Content-Type", "Retry-After", "Cache-Control"} {
			if v := resp.Header.Get(h); v != "" {
				w.Header().Set(h, v)
			}
		}
		answer, err := io.ReadAll(io.LimitReader(resp.Body, apiMaxAnswer+1))
		if err != nil || len(answer) > apiMaxAnswer {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, `{"error":"The answer was too large to pass on."}`)
			return
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(answer)
	})
}

func (s *Server) apiHTTP() *http.Client {
	s.apiOnce.Do(func() {
		if s.cfg.MeshClient != nil {
			s.apiCli = s.cfg.MeshClient
			return
		}
		tc := s.withOwn(s.cfg.Trust.Guard(clusterca.ControllerClientConfig(s.cfg.Trust.Roots, tls.Certificate{})))
		s.apiCli = &http.Client{
			Timeout:       35 * time.Second,
			Transport:     &http.Transport{TLSClientConfig: tc, Proxy: nil},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	})
	return s.apiCli
}

// startConnectorAPI listens for the connectors of this node until ctx ends.
func (s *Server) startConnectorAPI(ctx context.Context) {
	set := &APISet{Port: ConnectorAPIPort, Find: s.connectorNets, Handler: s.ConnectorForward}
	s.apiSet.Store(set)
	go set.Run(ctx)
}

// connectorListen is POST /v1/connector-listen/<install id>: look at the
// networks now and say whether a listener is up for that install. The
// controller asks before it starts the install's container.
func (s *Server) connectorListen(w http.ResponseWriter, r *http.Request) {
	w.Header().Set(ConnectorHeader, "1")
	id := r.PathValue("id")
	set := s.apiSet.Load()
	if !installIDRe.MatchString(id) || r.Method != http.MethodPost {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if set == nil {
		http.Error(w, "not ready", http.StatusServiceUnavailable)
		return
	}
	set.Sync(r.Context())
	_, ok := set.Addr(id)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]bool{"listening": ok})
}
