package service

import (
	"context"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/clusterca"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/extconn"
	"github.com/FyrmForge/stackr/internal/worker"
)

// startConnectorAPI listens for the connectors on the controller's own node:
// the gateway address of each install's network, nothing else. The panel
// runs with host networking, so it can bind there. Close stops it.
func (o *Orchestrator) startConnectorAPI() {
	if o.xconn.api != nil { // a test set its own in withSetup
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-o.stopNodes
		cancel()
	}()
	set := &worker.APISet{Port: extconn.APIPort, Find: o.connectorNets, Handler: o.connectorLocal}
	o.xconn.api = set
	o.track(func() { set.Run(ctx) })
}

// connectorNets are the controller node's installs' networks, from the rows.
func (o *Orchestrator) connectorNets(ctx context.Context) ([]worker.APINet, error) {
	id, err := o.controllerID(ctx)
	if err != nil {
		return nil, err
	}
	is, err := o.extconn.ListByNode(ctx, id)
	if err != nil {
		return nil, err
	}
	var out []worker.APINet
	for _, in := range is {
		p, perr := netip.ParsePrefix(in.Subnet)
		gw, gerr := extconn.Gateway(in.Subnet)
		if perr != nil || gerr != nil {
			continue // no network yet
		}
		out = append(out, worker.APINet{Install: in.ID, Subnet: p.Masked(), Gateway: gw})
	}
	return out, nil
}

// connectorLocal hands a call that arrived on n's listener straight to the
// connector API, marked with the controller's node and n's install.
func (o *Orchestrator) connectorLocal(n worker.APINet) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, err := o.controllerID(r.Context())
		if err != nil {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		ctx := WithConnectorNetwork(WithConnectorNode(r.Context(), id), n.Install)
		o.ConnectorAPI().ServeHTTP(w, r.WithContext(ctx))
	})
}

// meshConnectorAPI is a worker's forwarded connector call on the mesh
// listener. The node is the one in the worker certificate, never a header;
// the install and the source address are headers, believed only after that
// check. A node can only speak for the network of its own listener, and the
// handler still needs the token's install to be that one and to run on this
// node.
func (o *Orchestrator) meshConnectorAPI(w http.ResponseWriter, r *http.Request) {
	if o.cluster == nil || r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		http.Error(w, "worker cert required", http.StatusForbidden)
		return
	}
	peer, err := clusterca.Verify(o.cluster.roots(), r.TLS.PeerCertificates, clusterca.RoleWorker, "", time.Now())
	// A keep-alive connection outlives a revocation: check it per request.
	if err != nil || o.cluster.revoked(peer.Serial) {
		http.Error(w, "worker cert required", http.StatusForbidden)
		return
	}
	path, ok := strings.CutPrefix(r.URL.Path, worker.ConnectorAPIPrefix)
	install := r.Header.Get(worker.HeaderInstall)
	src, serr := netip.ParseAddr(r.Header.Get(worker.HeaderSource))
	if !ok || !strings.HasPrefix(path, "/v1/") || !worker.ValidInstallID(install) || serr != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	r2 := r.Clone(WithConnectorNetwork(WithConnectorNode(r.Context(), peer.NodeID), install))
	r2.URL.Path, r2.URL.RawPath, r2.RequestURI = path, "", ""
	r2.RemoteAddr = netip.AddrPortFrom(src.Unmap(), 0).String()
	r2.Header.Del(worker.HeaderInstall)
	r2.Header.Del(worker.HeaderSource)
	o.ConnectorAPI().ServeHTTP(w, r2)
}
