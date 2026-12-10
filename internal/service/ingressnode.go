package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
)

// ingressNodes are the nodes tagged ingress, the controller included.
func (o *Orchestrator) ingressNodes(ctx context.Context) []string {
	ids, _ := o.listIngressNodes(ctx)
	return ids
}

// listIngressNodes is ingressNodes with the read's error.
func (o *Orchestrator) listIngressNodes(ctx context.Context) ([]string, error) {
	ns, err := o.store.Nodes.List(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, n := range ns {
		if n.Status != node.StatusPending && slices.Contains(node.Tags(n), node.TagIngress) {
			out = append(out, n.ID)
		}
	}
	return out, nil
}

// ensureNodeProxy brings a worker's proxy container to its tags: tagged
// ingress = installspec.NodeProxy from the controller's own proxy image as
// stackr.system/stackr in the cluster registry,
// recreated when its spec stamp differs; untagged = none. The DNS-01 token
// never leaves the controller: workers get certificates by HTTP-01. The
// controller's proxy is the installer's, never touched here.
func (o *Orchestrator) ensureNodeProxy(ctx context.Context, nodeID string) error {
	ctl, err := o.controllerID(ctx)
	if err != nil || nodeID == ctl {
		return err
	}
	n, err := o.store.Nodes.Get(ctx, nodeID)
	if err != nil {
		return err
	}
	want := n.Status != node.StatusPending && slices.Contains(node.Tags(n), node.TagIngress)
	nctx := WithNode(ctx, nodeID)
	var spec installspec.Container
	if want {
		img, err := o.controllerStackrImage(ctx)
		if err != nil {
			return err
		}
		// The worker pulls the registry copy by digest, never ghcr
		// (systemimages.go); the digest exists once the publish ran.
		if err := o.waitStackrPublished(ctx); err != nil {
			return fmt.Errorf("proxy image on %s: %w", n.Name, err)
		}
		ref, err := stackrSystemRef(img)
		if err != nil {
			return fmt.Errorf("proxy image on %s: %w", n.Name, err)
		}
		spec = installspec.NodeProxy(ref)
		// Pull before the old proxy goes: a failed pull keeps ingress up.
		dctx, cancel := context.WithTimeout(nctx, 10*time.Second)
		_, err = o.docker.LocalDigest(dctx, spec.Image)
		cancel()
		if err != nil {
			if err := o.docker.Pull(nctx, spec.Image, "", io.Discard); err != nil {
				return fmt.Errorf("proxy image on %s: %w", n.Name, err)
			}
		}
	}
	cs, err := o.docker.List(nctx, map[string]string{installspec.LabelRole: "proxy"})
	if err != nil {
		return err
	}
	for _, c := range cs {
		if want && c.Labels[installspec.LabelSpec] == spec.Labels[installspec.LabelSpec] {
			return nil
		}
		if err := o.docker.StopRemove(nctx, c.ID); err != nil {
			return fmt.Errorf("remove old proxy on %s: %w", n.Name, err)
		}
	}
	if !want {
		return nil
	}
	// No proxy of ours runs there now, so a held 80 or 443 is someone
	// else's: say so instead of starting a Caddy that cannot bind.
	if cl, err := o.nodeExtras(nodeID); err == nil {
		if f, err := cl.Facts(ctx); err == nil && len(f.Busy) > 0 {
			return fmt.Errorf("ingress on %s: port %v is in use by something else; stackr's proxy needs 80 and 443", n.Name, f.Busy)
		}
	}
	if _, err := o.docker.Run(nctx, docker.ContainerSpec{
		Name: spec.Name, Image: spec.Image, Cmd: spec.Cmd, Env: spec.Env,
		Labels:  docker.System(spec.Labels, "proxy"),
		Volumes: spec.Volumes, HostNetwork: true, Restart: spec.Restart,
	}); err != nil {
		return fmt.Errorf("start proxy on %s: %w", n.Name, err)
	}
	// The first push must find the admin socket the new Caddy makes.
	w := o.caddyFor(nodeID)
	for i := 0; w != nil && i < 30; i++ {
		if resp, err := w.Caddy(ctx, http.MethodGet, "/config/", nil); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	return nil
}

// pushNodeProxy is the Syncer's PushNode: a worker's proxy is made (or
// brought up to date) before its config goes to it.
func (o *Orchestrator) pushNodeProxy(push func(context.Context, string, json.RawMessage) error) func(context.Context, string, json.RawMessage) error {
	return func(ctx context.Context, nodeID string, cfg json.RawMessage) error {
		if err := o.ensureNodeProxy(ctx, nodeID); err != nil {
			return err
		}
		return push(ctx, nodeID, cfg)
	}
}

// ingressTagged runs after a node's tags change: its proxy follows the
// ingress tag, then every ingress node gets its config again.
func (o *Orchestrator) ingressTagged(nodeID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := o.ensureNodeProxy(ctx, nodeID); err != nil {
		slog.Warn("ingress: node proxy", "node", nodeID, "err", err)
	}
	if err := o.SyncProxy(ctx); err != nil {
		slog.Warn("ingress: proxy sync", "err", err)
	}
}
