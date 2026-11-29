package service

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
)

// TileKindFor is the kind the new-tile dialog's questions make: what it is
// (app, database, slice), where an app starts from (image or repo) and what
// it runs as (service, cron, function). A cron or function takes a repo as
// well as an image: the build path is the same for them.
func TileKindFor(what, from, runs string) string {
	switch {
	case what == "database":
		return tile.Operated
	case what == "slice":
		return "slice"
	case runs == tile.Cron || runs == tile.Function:
		return runs
	case from == "repo":
		return tile.Service
	}
	return tile.Image
}

// TileBasics are the new-tile dialog's optional answers, applied to the tile
// before it is made (Apply) or after (Finish).
type TileBasics struct {
	Port       int
	Env        string // KEY=VALUE per line
	Volumes    string // one mount per line
	AutoDomain bool
	Domain     string // a host of its own
	Deploy     bool
}

// Apply sets what the tile row holds: port, volumes and env lines.
func (b TileBasics) Apply(t *Tile) error {
	if b.Port != 0 {
		t.ContainerPort = b.Port
	}
	if v := strings.TrimSpace(b.Volumes); v != "" {
		t.Volumes = v
	}
	if strings.TrimSpace(b.Env) == "" {
		return nil
	}
	m := map[string]string{}
	var bad []string
	for i, l := range strings.Split(b.Env, "\n") {
		l = strings.TrimRight(l, "\r")
		if s := strings.TrimSpace(l); s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		k, val, ok := strings.Cut(l, "=")
		if !ok || strings.TrimSpace(k) == "" {
			bad = append(bad, strconv.Itoa(i+1))
			continue
		}
		m[strings.TrimSpace(k)] = val
	}
	switch len(bad) {
	case 0:
	case 1:
		return errs.Invalidf("env", "Line %s is not KEY=VALUE.", bad[0])
	default:
		return errs.Invalidf("env", "Lines %s are not KEY=VALUE.", strings.Join(bad, ", "))
	}
	blob, _ := json.Marshal(m)
	t.EnvJSON = string(blob)
	return nil
}

// FinishTile is what follows a create in the dialog: the tile's domain,
// then its first deploy. The tile exists whatever this returns.
func (o *Orchestrator) FinishTile(ctx context.Context, t Tile, b TileBasics) error {
	if b.AutoDomain || b.Domain != "" {
		if _, err := o.AttachDomain(ctx, t.ID, DomainSpec{Auto: b.AutoDomain, Host: strings.TrimSpace(b.Domain)}); err != nil {
			return err
		}
	}
	if b.Deploy {
		_, err := o.Deploy(ctx, t.ID)
		return err
	}
	return nil
}
