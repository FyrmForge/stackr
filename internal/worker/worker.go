// Package worker is the node program behind `stackrd worker`: one mTLS
// listener that reverse-proxies the Docker API unchanged to the local socket
// and serves the extras API v1 under /v1/ (facts, iptables, wg, saved state,
// replay, Caddy admin pass-through). Calls are only ever added to v1.
// "Worker" here is the node role, not the flow/jobs runners.
package worker

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/FyrmForge/stackr/internal/hostdisk"
)

// APIVersion is sent in VersionHeader on every response.
const (
	APIVersion    = "1"
	VersionHeader = "X-Stackr-Worker-Api"
)

// Runner runs one command, feeding stdin (may be nil), returning combined output.
type Runner interface {
	Run(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error)
}

// WGApplier applies a wg config (wgapply owns the format; it is opaque here).
type WGApplier interface {
	Apply(ctx context.Context, config []byte) error
}

type Config struct {
	Version    string      // stackr build, reported in facts
	TLS        *tls.Config // built by the caller; client certs required
	Addr       string      // listen address
	DockerSock string      // local Docker unix socket
	CaddySock  string      // Caddy admin unix socket ("" = pass-through off)
	StateDir   string
	Runner     Runner    // iptables-restore, iptables, ip
	WG         WGApplier // nil = /v1/wg answers 501
	Mesh       MeshConfig
	AliveAddr  string        // public liveness listener (AlivePort); "" = off
	Recover    RecoverConfig // recovery through the panel; no cert = off
	// Trust is the live trust list and controller allow list; nil = loaded
	// from cluster-ca.crt in StateDir.
	Trust *Trust
	// RenewCertNow renews the node cert once at start even when not due.
	RenewCertNow bool
	Conntrack    string // conntrack table for /v1/traffic ("" = /proc/net/nf_conntrack)
	// Cut deletes conntrack flows for /v1/conntrack-cut; nil = the kernel's,
	// over netlink (tests swap it).
	Cut func([]Cut) error
	// HostRoot prefixes /proc and /sys/fs/cgroup for /v1/metrics ("" on a
	// worker; the panel container's read-only binds of the host's).
	HostRoot string
	// DiskPath is the filesystem /v1/metrics reports ("" = /).
	DiskPath string
	// DockerUserWait bounds how long replay waits for the DOCKER-USER chain
	// (0 = 2m); DockerUserPoll is the gap between checks (0 = 1s).
	DockerUserWait time.Duration
	DockerUserPoll time.Duration
	// MeshClient and MeshURL stand in, for tests, for the node certificate
	// client and the controller address of the applied mesh spec in the
	// connector API forward.
	MeshClient *http.Client
	MeshURL    string
	// PublicIP is the outside lookup of /v1/public-ip; nil = pubip.Lookup.
	PublicIP func(context.Context) (netip.Addr, error)
	// Tunnel is the CONNECT route's test seam; zero = the real route.
	Tunnel TunnelConfig
}

type Server struct {
	cfg      Config
	docker   *http.Client   // the tunnel's inspect calls, one client for the pooled conns
	mu       sync.Mutex     // serialises applies and replay
	resuming sync.WaitGroup // a resumed rotation in flight
	ctx      context.Context
	cancel   context.CancelFunc
	mesh     meshState
	// born is the process's monotonic zero; lastCtl is when the controller
	// last called, as an offset from it.
	born    time.Time
	lastCtl atomic.Int64
	// lease binds primaries to the panel's contact (lease.go).
	lease leaseState
	// disks is the registered-disk registry and its refresh cache (disks.go).
	dmu         sync.Mutex
	disks       diskState
	readDisk    func(ctx context.Context, path string) (hostdisk.Stamp, uint64, uint64, error)
	diskEvery   time.Duration
	diskTimeout time.Duration
	diskTemp    bool    // tests: the host root is a temp dir
	own         ownCert // the node cert, swapped on renewal
	// renewNow makes the next cert check renew even when not due, once.
	renewNow atomic.Bool
	// renewKick wakes the cert check early: a new signing root arrived.
	renewKick chan struct{}
	// apiCli is the connector API's client to the controller (connectorapi.go).
	apiOnce sync.Once
	apiCli  *http.Client
	apiSet  atomic.Pointer[APISet]

	// What replay put in, for lateReplicas (remap.go); under mu. pushed: the
	// controller's own rules are in, the saved ones must not come back.
	savedChains, liveScript string
	missing, pushed         bool
	complete                bool // the last replay got to its end
	lateEvery               time.Duration
}

func New(cfg Config) *Server {
	if cfg.DockerUserWait == 0 {
		cfg.DockerUserWait = 2 * time.Minute
	}
	if cfg.DockerUserPoll == 0 {
		cfg.DockerUserPoll = time.Second
	}
	if cfg.Trust == nil {
		cfg.Trust = NewTrust(filepath.Join(cfg.StateDir, "cluster-ca.crt"))
	}
	s := &Server{cfg: cfg, born: time.Now(), renewKick: make(chan struct{}, 1)}
	s.mesh.up = map[string]any{}
	if cfg.TLS != nil && len(cfg.TLS.Certificates) > 0 {
		s.own.set(cfg.TLS.Certificates[0])
	} else {
		s.own.set(cfg.Recover.Own)
	}
	s.docker = &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		IdleConnTimeout: 30 * time.Second,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", s.cfg.DockerSock)
		}}}
	s.renewNow.Store(cfg.RenewCertNow)
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.readDisk, s.diskEvery, s.diskTimeout = s.readDiskDefault, diskEvery, diskTimeout
	s.lateEvery = 2 * time.Second
	s.heardController() // a fresh start gives the controller its full window
	return s
}

func unixProxy(sock string) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Scheme = "http"
			r.Out.URL.Host = "local"
			r.Out.Host = "local"
		},
		// Streams (logs, events, attach) must not buffer.
		FlushInterval: -1,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sock)
			},
		},
	}
}

// Handler is the whole surface; anything outside /v1/ is the Docker API.
// Docker's own version prefix is /v1.NN/, which never matches "/v1/".
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/facts", s.facts)
	mux.HandleFunc("POST /v1/iptables", s.iptables)
	mux.HandleFunc("POST /v1/allow-tcp", s.allowTCP)
	mux.HandleFunc("POST /v1/conntrack-cut", s.cut)
	mux.HandleFunc("POST /v1/wg", s.wg)
	mux.HandleFunc("POST /v1/mesh", s.postMesh)
	mux.HandleFunc("GET /v1/mesh", s.getMesh)
	mux.HandleFunc("POST "+RotatePath, s.postRotate)
	mux.HandleFunc("PUT /v1/state", s.putState)
	mux.HandleFunc("PUT /v1/disks", s.putDisks)
	mux.HandleFunc("GET /v1/state", s.getState)
	mux.HandleFunc("PUT "+LeasePath, s.putLease)
	mux.HandleFunc("POST /v1/replay", s.replay)
	mux.HandleFunc("POST /v1/probe", s.probe)
	mux.HandleFunc("GET /v1/traffic", s.traffic)
	mux.HandleFunc("GET /v1/metrics", s.metrics)
	mux.HandleFunc("POST "+PublicIPRoute, s.publicIP)
	if s.cfg.CaddySock != "" {
		mux.Handle("/v1/caddy/", http.StripPrefix("/v1/caddy", unixProxy(s.cfg.CaddySock)))
	}
	mux.HandleFunc(ConnectorListenRoute+"{id}", s.connectorListen)
	mux.HandleFunc(ConnectorRoute+"{id}", s.connector)
	mux.HandleFunc(ConnectorRoute+"{id}/{rest...}", s.connector)
	mux.Handle("/", unixProxy(s.cfg.DockerSock))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(VersionHeader, APIVersion)
		s.heardController()
		// ServeMux does not route an authority form CONNECT to its own
		// pattern (it answers 405 or hands it to "/"), so it is taken here.
		if r.Method == http.MethodConnect {
			s.tunnel(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// Run serves until ctx ends. HTTP/1.1 only: hijacked and upgraded streams
// (attach, exec) do not exist over h2.
func Run(ctx context.Context, cfg Config) error {
	// A swap the helper never finished (Docker or the host died while it
	// waited) is put back here, then the service restarts onto the old binary.
	if ok, err := RestoreStaleSwap(SwapBinDir, time.Now()); err != nil {
		slog.Error("worker: stale swap not restored", "err", err)
	} else if ok {
		slog.Warn("worker: an unconfirmed upgrade was left pending; the old binaries are back, restarting")
		return errors.New("rolled back an unconfirmed upgrade")
	}
	// Still pending: if the helper dies before its deadline nobody else puts
	// the old binaries back, so this process does it then and exits for the
	// service manager to start the old one.
	go WatchSwap(ctx, SwapBinDir, func() {
		slog.Warn("worker: the upgrade was not confirmed by its deadline; the old binaries are back, restarting")
		os.Exit(1)
	})
	if cfg.TLS == nil {
		return errors.New("worker: tls config required")
	}
	s := New(cfg)
	defer s.Stop()
	tc := cfg.TLS.Clone()
	tc.NextProtos = []string{"http/1.1"}
	if len(s.own.get().Certificate) > 0 {
		tc.Certificates, tc.GetCertificate = nil, s.serverCert
		go s.renewLoop()
	}
	if s.ResumeRotation() {
		slog.Warn("worker: a key rotation was cut short by a restart; resuming it")
	}
	s.ReplayDisks()
	s.leaseBoot() // what an earlier run bound is stopped before this one serves
	raw, err := (&net.ListenConfig{Control: freebind}).Listen(ctx, "tcp", cfg.Addr)
	if err != nil {
		return err
	}
	ln := tls.NewListener(raw, tc)
	enableAcct()
	s.startDNS(ctx)
	s.startConnectorAPI(ctx)
	go s.reassertLoop()
	go s.leaseLoop(2 * time.Second)
	if len(cfg.Recover.Own.Certificate) > 0 {
		go s.recoverLoop(15 * time.Second)
	}
	if cfg.AliveAddr != "" {
		go func() {
			if err := serveAlive(ctx, cfg.AliveAddr); err != nil {
				slog.Error("worker: liveness listener", "err", err)
			}
		}()
	}
	// A restart restores the saved state (wg, routes, chains, exits) on its own.
	go func() {
		if err := s.replayState(ctx); err != nil {
			slog.Error("worker: replay at start", "err", err)
		}
		s.lateReplicas(ctx)
	}()
	return serve(ctx, ln, s.Handler())
}

func serve(ctx context.Context, ln net.Listener, h http.Handler) error {
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 30 * time.Second}
	done := make(chan struct{})
	go func() {
		<-ctx.Done()
		sc, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sc)
		close(done)
	}()
	err := srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		<-done
		return nil
	}
	return err
}

// The worker swap's state file lives next to the binaries it swaps. The
// helper writes "pending <deadline unix>" before it replaces them, the
// controller's explicit commit rewrites it to "committed", and the helper
// removes it after a rollback. SIGTERM, a stop or the deadline never commit.
const (
	SwapBinDir   = "/usr/local/bin"
	swapState    = ".stackr-swap"
	swapSlack    = 30 * time.Second
	swapPendingK = "pending "
	swapDoneK    = "committed"
)

// SwapBinaries are what a worker upgrade replaces together.
// ponytail: the list is fixed; a third binary in the image is one more entry.
var SwapBinaries = []string{"stackrd", "stackr-install"}

// SwapPending records that a swap is waiting for its commit until deadline.
func SwapPending(bin string, deadline time.Time) error {
	return os.WriteFile(filepath.Join(bin, swapState), []byte(swapPendingK+strconv.FormatInt(deadline.Unix(), 10)), 0o644)
}

// SwapCommit marks the pending swap as confirmed. It fails when none is pending.
func SwapCommit(bin string) error {
	if _, ok := swapDeadline(bin); !ok {
		return errors.New("no swap is waiting for a commit")
	}
	return os.WriteFile(filepath.Join(bin, swapState), []byte(swapDoneK), 0o644)
}

// SwapCommitted reports whether the swap was committed.
func SwapCommitted(bin string) bool {
	b, err := os.ReadFile(filepath.Join(bin, swapState))
	return err == nil && string(b) == swapDoneK
}

// SwapClear removes the state after a rollback.
func SwapClear(bin string) { _ = os.Remove(filepath.Join(bin, swapState)) }

func swapDeadline(bin string) (time.Time, bool) {
	b, err := os.ReadFile(filepath.Join(bin, swapState))
	if err != nil || !strings.HasPrefix(string(b), swapPendingK) {
		return time.Time{}, false
	}
	sec, err := strconv.ParseInt(strings.TrimPrefix(string(b), swapPendingK), 10, 64)
	return time.Unix(sec, 0), err == nil
}

// WatchSwap waits out a pending swap's deadline and, if it is still not
// committed then, restores the old binaries and calls restored.
func WatchSwap(ctx context.Context, bin string, restored func()) {
	dl, ok := swapDeadline(bin)
	if !ok {
		return
	}
	t := time.NewTimer(time.Until(dl.Add(swapSlack)) + time.Second)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return
	case <-t.C:
	}
	if ok, err := RestoreStaleSwap(bin, time.Now()); err != nil {
		slog.Error("worker: stale swap not restored", "err", err)
	} else if ok {
		restored()
	}
}

// RestoreStaleSwap puts the .prev binaries back when a swap is still pending
// well past its deadline: the helper is gone and nobody committed.
func RestoreStaleSwap(bin string, now time.Time) (bool, error) {
	dl, ok := swapDeadline(bin)
	if !ok || now.Before(dl.Add(swapSlack)) {
		return false, nil
	}
	var errs []error
	for _, n := range SwapBinaries {
		if err := os.Rename(filepath.Join(bin, n+".prev"), filepath.Join(bin, n)); err != nil && !os.IsNotExist(err) {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return false, err
	}
	SwapClear(bin)
	return true, nil
}
