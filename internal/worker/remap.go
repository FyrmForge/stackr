package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"
)

// A saved chains script names replicas by address, and Docker hands those out
// again in start order after a restart: put today's addresses back in.

type remapCtr struct {
	State           string
	Labels          map[string]string
	NetworkSettings struct {
		Networks map[string]struct {
			IPAddress  string
			IPAMConfig struct{ IPv4Address string }
		}
	}
}

// replicaField is the index of the field holding a replica address, else -1.
// Only the OWN chains: STACKR-IN returns the controller's /32 too.
func replicaField(f []string) int {
	n := len(f)
	switch {
	case n < 4 || f[0] != "-A":
	case strings.HasPrefix(f[1], "STKR-") && f[n-2] == "--to-destination":
		return n - 1
	case (f[1] == "STACKR-FWD-OWN" || f[1] == "STACKR-IN-OWN") && f[2] == "-s" &&
		strings.HasSuffix(f[3], "/32") && f[n-2] == "-j" && f[n-1] == "RETURN":
		return 3
	}
	return -1
}

// currentAddrs are the running replicas of the tile whose pause is pinned to
// vip. Only pinned: an unpinned pause may have taken another app's address.
func currentAddrs(vip string, cs []remapCtr) []string {
	var tile, network string
	for _, c := range cs {
		for name, n := range c.NetworkSettings.Networks {
			if c.Labels[labelRole] == "pause" && n.IPAMConfig.IPv4Address == vip {
				if tile != "" && tile != c.Labels[labelTile] {
					return nil // two apps claim it: never guess
				}
				tile, network = c.Labels[labelTile], name
			}
		}
	}
	var out []string
	for _, c := range cs {
		if tile != "" && c.Labels[labelTile] == tile && c.Labels[labelRole] == "replica" && c.State == "running" {
			if a, err := netip.ParseAddr(c.NetworkSettings.Networks[network].IPAddress); err == nil && a.Is4() {
				out = append(out, a.String())
			}
		}
	}
	slices.Sort(out)
	return out
}

// remap rewrites a saved chains script for the containers cs. A VIP with no
// replica now stays empty: offline, never another app. missing = some VIP has
// fewer replicas than it had saved.
func remap(chains string, cs []remapCtr) (script string, missing bool) {
	lines := strings.Split(chains, "\n")
	old := map[string][]string{} // vip -> saved replicas
	owner := map[string]string{} // saved replica -> its vip, "" = two claim it
	for _, l := range lines {
		f := strings.Fields(l)
		if i := replicaField(f); i > 3 {
			vip := strings.TrimPrefix(f[1], "STKR-")
			old[vip] = append(old[vip], f[i])
			if o, seen := owner[f[i]]; seen && o != vip {
				owner[f[i]] = ""
			} else {
				owner[f[i]] = vip
			}
		}
	}
	to := map[string]string{} // saved replica -> current
	for vip, reps := range old {
		now := currentAddrs(vip, cs)
		missing = missing || len(now) < len(reps)
		// With fewer than saved, addresses repeat: the shares still add up
		// to all the traffic, and a doubled LAN line is harmless.
		for i, rep := range reps {
			if owner[rep] == "" { // stale under one of them: whose is unknown
				missing = true
			} else if len(now) > 0 {
				to[rep] = now[i%len(now)]
			}
		}
	}
	out := lines[:0]
	for _, l := range lines {
		f := strings.Fields(l)
		if i := replicaField(f); i >= 0 {
			addr := strings.TrimSuffix(f[i], "/32")
			// No VIP for it (a replica then at its health gate): dropped.
			if to[addr] == "" {
				continue
			}
			f[i] = to[addr] + f[i][len(addr):]
			l = strings.Join(f, " ")
		}
		out = append(out, l)
	}
	return strings.Join(out, "\n"), missing
}

// liveChains is remap against the node's containers, stopped ones included.
func (s *Server) liveChains(ctx context.Context, chains string) (string, bool, error) {
	var cs []remapCtr
	if strings.Contains(chains, "--to-destination ") {
		f := url.QueryEscape(`{"label":["` + labelManaged + `=true"]}`)
		req, err := http.NewRequestWithContext(ctx, "GET", "http://local/containers/json?all=true&filters="+f, nil)
		if err != nil {
			return "", false, err
		}
		resp, err := s.docker.Do(req)
		if err != nil {
			return "", false, fmt.Errorf("list containers: %w", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return "", false, fmt.Errorf("list containers: %s", resp.Status)
		}
		if err := json.NewDecoder(resp.Body).Decode(&cs); err != nil {
			return "", false, fmt.Errorf("list containers: %w", err)
		}
	}
	script, missing := remap(chains, cs)
	return script, missing, nil
}

// lateReplicas replays again while replicas are missing (a Docker that did not
// answer counts), until the controller has pushed its own rules.
func (s *Server) lateReplicas(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.lateEvery):
		}
		s.mu.Lock()
		if s.pushed || !s.missing {
			s.mu.Unlock()
			return
		}
		var err error
		if script, _, lerr := s.liveChains(ctx, s.savedChains); lerr == nil && script != s.liveScript {
			// Its restore emptied the chains the exits have rules in.
			err = errors.Join(s.replayLocked(ctx), s.reassert(ctx))
		}
		s.mu.Unlock()
		if err != nil {
			slog.Error("worker: replay of late replicas", "err", err)
		}
	}
}
