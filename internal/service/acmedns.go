package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/libdns/libdns"

	"github.com/FyrmForge/stackr/internal/clusterca"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/worker"
)

// acmedns.go is ACME DNS-01 through stackrd: every proxy's
// `dns.providers.stackr` module posts its challenge records here, over the
// DNS socket in the proxy admin dir on the controller, or through
// `stackrd worker` and the mesh listener from an ingress worker. The
// provider key never leaves this process.

// ACMEChallenge appends (del false) or deletes the ACME challenge records
// rs in zone through the connector that manages zone, under the zone's lock.
func (o *Orchestrator) ACMEChallenge(ctx context.Context, del bool, zone string, rs []libdns.RR) ([]libdns.RR, error) {
	row, err := o.dns.Challenge(ctx, zone, rs)
	if err != nil {
		return nil, err
	}
	nodeID, fromWorker := ctx.Value(acmeNode{}).(string)
	if fromWorker {
		check := rs
		if del {
			// The host may be gone since the append: a worker may always
			// delete what it made, or the record stays in the owner's zone.
			check = slices.DeleteFunc(slices.Clone(rs), func(r libdns.RR) bool {
				_, made := o.acmeMade.Load(acmeKey(nodeID, row.Name, r))
				return made
			})
		}
		if len(check) > 0 {
			if err := o.acmeHostsServed(ctx, nodeID, row.Name, check); err != nil {
				return nil, err
			}
		}
	}
	_, raw, err := o.dnsAccountAs(ctx, row.OrgID, row.ConnectorID, false) // an org reads its certificate errors: never names a node
	if err != nil {
		return nil, err
	}
	p := o.dns.Locked(row.ConnectorID, raw)
	in := make([]libdns.Record, len(rs))
	for i, r := range rs {
		in[i] = r
	}
	call := p.Append
	if del {
		call = p.Delete
	}
	got, err := call(ctx, row.Name, in)
	if err != nil {
		return nil, providerError{err}
	}
	if fromWorker {
		for _, r := range rs {
			if k := acmeKey(nodeID, row.Name, r); del {
				o.acmeMade.Delete(k)
			} else {
				o.acmeMade.Store(k, struct{}{})
			}
		}
	}
	out := make([]libdns.RR, len(got))
	for i, r := range got {
		out[i] = r.RR()
	}
	return out, nil
}

// acmeKey is one challenge record as node nodeID wrote it.
func acmeKey(nodeID, zone string, r libdns.RR) string {
	return strings.Join([]string{nodeID, zone, strings.ToLower(r.Name), r.Data}, "\x00")
}

// acmeNode marks a challenge call that came from a worker, by its node id.
type acmeNode struct{}

// acmeHostsServed refuses a challenge from node nodeID for a name it does
// not serve: the controller's own proxy may answer for any host, an ingress
// worker only for hosts routed to it (a wildcard host is challenged at its
// base name, and so is the wildcard certificate of a served host's parent).
func (o *Orchestrator) acmeHostsServed(ctx context.Context, nodeID, zone string, rs []libdns.RR) error {
	all, complete := o.certHostsOf(ctx, true)
	if !complete {
		return providerError{errors.New("hosts of the node could not be read")}
	}
	served := map[string]bool{}
	var hosts []string
	for _, h := range all[nodeID] {
		served[strings.ToLower(h.Host)] = true
		hosts = append(hosts, h.Host)
	}
	// the wildcard of a served host's parent is challenged at that parent
	for _, w := range domain.WildcardSubjects([]string{zone}, hosts) {
		served[strings.TrimPrefix(w.Subject, "*.")] = true
	}
	for _, r := range rs {
		host := strings.ToLower(zone)
		if rest, ok := strings.CutPrefix(r.Name, "_acme-challenge."); ok {
			host = strings.ToLower(rest + "." + zone)
		}
		if !served[host] && !served["*."+host] {
			return errs.Refusedf("%s is not served by this node", host)
		}
	}
	return nil
}

// providerError is the provider's own failure on a challenge call: a 502
// to the proxy, which retries, never the 4xx of a refused call.
type providerError struct{ err error }

func (e providerError) Error() string { return e.err.Error() }
func (e providerError) Unwrap() error { return e.err }

// managedDomains is every managed domain's name, for the proxy config.
func (o *Orchestrator) managedDomains(ctx context.Context) []string {
	names, err := o.dns.Names(ctx)
	if err != nil {
		slog.Warn("proxy: managed domains not read", "err", err)
	}
	return names
}

// dnsHandler serves worker.DNSAppendPath and worker.DNSDeletePath.
func (o *Orchestrator) dnsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != worker.DNSAppendPath && r.URL.Path != worker.DNSDeletePath {
		http.NotFound(w, r)
		return
	}
	var in worker.DNSRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&in); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	out, err := o.ACMEChallenge(r.Context(), r.URL.Path == worker.DNSDeletePath, in.Zone, in.Records)
	if err != nil {
		var pe providerError
		_, invalid := errs.IsInvalid(err)
		code := http.StatusBadGateway // the provider's own failure, whatever the kind made of it
		switch {
		case errors.As(err, &pe):
		case invalid:
			code = http.StatusBadRequest
		case errors.Is(err, errs.ErrRefused) || errors.Is(err, errs.ErrNotFound):
			code = http.StatusForbidden
		}
		slog.Warn("acme dns: refused", "zone", in.Zone, "err", err)
		http.Error(w, err.Error(), code)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(worker.DNSRequest{Zone: in.Zone, Records: out})
}

// meshDNS is the DNS paths on the mesh listener: an ingress worker's proxy
// through `stackrd worker`, worker cert required.
func (o *Orchestrator) meshDNS(w http.ResponseWriter, r *http.Request) {
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		http.Error(w, "worker cert required", http.StatusForbidden)
		return
	}
	peer, err := clusterca.Verify(o.cluster.roots(), r.TLS.PeerCertificates, clusterca.RoleWorker, "", time.Now())
	// A keep-alive connection outlives a revocation: check it per request.
	if err != nil || o.cluster.revoked(peer.Serial) {
		http.Error(w, "worker cert required", http.StatusForbidden)
		return
	}
	// Only a node that runs a proxy asks for certificates: any other
	// worker's cert must not be able to write records in a managed domain.
	n, err := o.store.Nodes.Get(r.Context(), peer.NodeID)
	if err != nil || n.Status == node.StatusPending || !slices.Contains(node.Tags(n), node.TagIngress) {
		http.Error(w, "only an ingress node may answer a DNS challenge", http.StatusForbidden)
		return
	}
	o.dnsHandler(w, r.WithContext(context.WithValue(r.Context(), acmeNode{}, peer.NodeID)))
}

// dnsSocket is the controller's DNS socket on the host, next to Caddy's
// admin socket; "" when the admin API is not a unix socket (dev).
func (o *Orchestrator) dnsSocket() string {
	admin, ok := strings.CutPrefix(o.cfg.ProxyAdmin, "unix://")
	if !ok {
		return ""
	}
	return filepath.Join(filepath.Dir(admin), worker.DNSSocket)
}

// dnsSocketCheck is how often a panel checks that something still serves its DNS socket.
var dnsSocketCheck = 30 * time.Second

// startDNSSocket serves the DNS socket to the controller's proxy until Close.
// A self-upgrade runs the new panel next to the old one and the new one takes
// the socket over. If its trial fails it stops and leaves a dead socket file,
// so the old panel, still running, checks the socket and serves it again.
func (o *Orchestrator) startDNSSocket() {
	sock := o.dnsSocket()
	if sock == "" || !o.serveDNSSocket(sock) {
		return
	}
	every := dnsSocketCheck
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-o.stopNodes:
				return
			case <-t.C:
				if dnsSocketServed(sock) {
					continue
				}
				// A new panel takes the socket over between its remove and
				// its listen: look twice before taking it back.
				time.Sleep(time.Second)
				if dnsSocketServed(sock) {
					continue
				}
				slog.Warn("acme dns: socket not served, serving it again", "sock", sock)
				o.serveDNSSocket(sock)
			}
		}
	}()
}

func dnsSocketServed(sock string) bool {
	c, err := net.DialTimeout("unix", sock, time.Second)
	if err == nil {
		_ = c.Close()
	}
	return err == nil
}

// serveDNSSocket takes the socket path over and serves it until Close.
func (o *Orchestrator) serveDNSSocket(sock string) bool {
	_ = os.Remove(sock) // a stale socket from the last run
	ln, err := net.Listen("unix", sock)
	if err != nil {
		slog.Error("acme dns: socket", "sock", sock, "err", err)
		return false
	}
	// The old panel's exit must not unlink the socket the new one now serves.
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	srv := &http.Server{Handler: http.HandlerFunc(o.dnsHandler), ReadHeaderTimeout: 10 * time.Second}
	go func() { <-o.stopNodes; _ = srv.Close() }()
	go func() {
		if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			slog.Error("acme dns: socket", "sock", sock, "err", err)
		}
	}()
	return true
}
