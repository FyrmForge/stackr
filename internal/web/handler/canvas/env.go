package canvas

import (
	"cmp"
	"context"
	"maps"
	"net/http"
	neturl "net/url"
	"slices"
	"strconv"
	"strings"

	hamrmw "github.com/FyrmForge/hamr/pkg/middleware"
	"github.com/FyrmForge/hamr/pkg/respond"
	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	comp "github.com/FyrmForge/stackr/internal/ui/components"
	"github.com/FyrmForge/stackr/internal/ui/dialog"
	envui "github.com/FyrmForge/stackr/internal/ui/drawer/env"
	"github.com/FyrmForge/stackr/internal/ui/drawer/vars"
	"github.com/FyrmForge/stackr/internal/ui/drawer/volume"
	placementui "github.com/FyrmForge/stackr/internal/ui/placement"
	"github.com/FyrmForge/stackr/internal/web/render"
)

func (h *handler) envTab(c *echo.Context, cd card, f *comp.DrawerView) (templ.Component, error) {
	ctx, e, write := c.Request().Context(), cd.s.Env, can(c, cd.s, "env.write")
	// a move that ran or runs shows its progress as the last tab
	ms, _ := h.orch.EnvMoveStatus(ctx, e.ID)
	if ms != nil && (ms.Active || f.Tab == "moving") {
		if !slices.Contains(f.Tabs, "moving") {
			f.Tabs = append(slices.Clone(f.Tabs), "moving")
		}
		f.Labels = maps.Clone(f.Labels)
		if f.Labels == nil {
			f.Labels = make(map[string]string)
		}
		f.Labels["moving"] = "Move progress"
	}
	// the Logs tab needs the kept history, and the verb that reads it
	if !h.orch.LogsOn() || !can(c, cd.s, "tile.read") {
		f.Tabs = slices.DeleteFunc(slices.Clone(f.Tabs), func(t string) bool { return t == "logs" })
		if f.Tab == "logs" {
			f.Tab = f.Tabs[0]
		}
	}
	switch f.Tab {
	case "moving":
		return placementui.Load(render.MoveStatusURL(urlOf(cd.s)+"/-/placement", c.QueryParam("move_id"))), nil
	case "logs":
		v, err := render.LogHistory(c, h.orch, cd.s)
		if err != nil {
			return nil, err
		}
		if can(c, cd.s, "env.logs.purge") {
			p := dialog.PurgeLogs(e.Name, f.Base+"/logs/purge", "#"+comp.DrawerRoot)
			v.Purge = &p
		}
		return envui.Logs(v), nil
	case "releases":
		return h.releasesTab(c, cd, f)
	case "sync":
		return h.syncTab(c, cd, f)
	}
	return h.envSettings(c, cd, f, write, ms)
}

// envSettings is the Settings tab: one accordion row per group, each closed
// row summing up its values. ?open= (or a saved form's open) names the row
// open on load.
// canvasLink is the env's canvas for the drawer's "open the canvas" link, ""
// when the drawer is already on it.
func canvasLink(c *echo.Context, canvas string) string {
	path := c.Request().URL.Path
	if cur := c.Request().Header.Get("HX-Current-URL"); cur != "" {
		u, err := neturl.Parse(cur)
		if err != nil {
			return canvas
		}
		path = u.Path
	}
	if strings.TrimSuffix(path, "/") == canvas {
		return ""
	}
	return canvas
}

func (h *handler) envSettings(c *echo.Context, cd card, f *comp.DrawerView, write bool, ms *service.MoveStatus) (templ.Component, error) {
	ctx, e := c.Request().Context(), cd.s.Env
	ts, err := h.orch.Tiles(ctx, e.ID)
	if err != nil {
		return nil, err
	}
	cascade, err := h.cascadeForm(c, cd, e.Settings)
	if err != nil {
		return nil, err
	}
	changed := anyChanged(cascade.Rows)
	es, err := h.orch.Ladder(ctx, e.StackID)
	if err != nil {
		return nil, err
	}
	set, secret, err := h.varCounts(c, cd.s, es)
	if err != nil {
		return nil, err
	}
	pv, err := h.orch.Placement(ctx, service.ScopeEnv, e.ID)
	if err != nil {
		return nil, err
	}
	vols, err := h.orch.ListEnvVolumes(ctx, e.ID)
	if err != nil {
		return nil, err
	}
	placementURL := urlOf(cd.s) + "/-/placement"
	v := envui.SettingsView{
		Name:            e.Name,
		Tiles:           len(ts),
		Canvas:          canvasLink(c, urlOf(cd.s)),
		Path:            cd.s.Org.Slug + " / " + cd.s.Stack.Slug + " / " + e.Slug,
		From:            e.FromKind,
		Branch:          e.FromBranch,
		Auto:            e.Auto,
		Below:           below(es, e.ID),
		Color:           e.Color,
		Cascade:         cascade,
		Volumes:         h.volumesView(c, urlOf(cd.s), vols, f.Base, write),
		Vars:            varsLoad(cd.s),
		Placement:       placementui.Load(placementURL),
		PlacementStream: render.PlacementMoveEvents(placementURL, e.PlacementID, ms),
		Open:            c.FormValue("open"),
		Refresh:         f.Base + "?tab=settings",
	}
	if v.Lock, err = h.lockView(c, cd, f.Base); err != nil {
		return nil, err
	}
	if nu, err := h.orch.EnvNetwork(ctx, e.ID); err == nil {
		v.Net = envui.NetView{Show: true, Needed: nu.Needed}
		if write && nu.Needed {
			v.Net.Upgrade = dialog.UpgradeNetwork(e.Name, nu.Neighbours, f.Base+"/network-upgrade", "#"+comp.DrawerRoot)
		}
	}
	v.Sums = envui.Sums{
		General:          envui.GeneralSummary(e.Name, e.Color, v.Lock),
		Deploys:          envui.DeploysSummary(e.FromKind, e.FromBranch, e.Auto, v.Below),
		Resources:        envui.ResourcesSummary(cascade.Rows),
		ResourcesChanged: changed,
		Volumes:          envui.VolumesSummary(len(vols.Volumes)),
		Variables:        comp.VarsSummary(set, secret),
		VariablesChanged: set > 0,
		Placement:        envui.PlacementSummary(pv.PinName, pv.IngressName, exitOf(pv.Rungs)),
		PlacementChanged: placementui.Changed(service.ScopeEnv, pv.Pin, pv.Ingress, pv.Inherited, len(pv.Rungs)),
	}
	if ms != nil && ms.Active {
		switch {
		case ms.NeedsAttention:
			v.Sums.Placement = "Move needs attention"
		case ms.ToPlacement != "":
			v.Sums.Placement = "Moving to " + ms.ToPlacement
		default:
			v.Sums.Placement = "Moving"
		}
	}
	if write {
		v.Base = f.Base
		v.Delete = dialog.DeleteEnv(e.Name, f.Base+"/delete", "#"+comp.DrawerRoot)
	} else {
		v.Cascade.ReadOnly, v.Cascade.Why = true, "Only members and owners can change resources."
	}
	return envui.Settings(v), nil
}

// backupDests is where each volume's Back up first writes, by volume id. A
// volume whose destination cannot be told has none: its confirm lacks the tick.
func (h *handler) backupDests(c *echo.Context, vs service.EnvVolumes) map[string]string {
	out := map[string]string{}
	for _, ev := range vs.Volumes {
		if d, err := h.orch.BackupFirstDest(c.Request().Context(), ev.ID); err == nil {
			out[ev.ID] = render.DestName(d)
		}
	}
	return out
}

// volumesView is the Volumes row: Add and each Remove only for a writer on
// an env the panel may change (a stack file declares a managed one's).
func (h *handler) volumesView(c *echo.Context, page string, vs service.EnvVolumes, base string, write bool) envui.VolumesView {
	ctx, dests := c.Request().Context(), h.backupDests(c, vs)
	edit := write && !vs.Managed
	v := envui.VolumesView{Live: base + "?tab=settings"}
	switch {
	case edit:
		v.Add = base + "/volumes"
	case vs.Managed:
		v.Why = "The stack file declares this env's volumes."
	default:
		v.Why = "Only members and owners can change volumes."
	}
	dataJobs, _ := h.orch.VolumeDataJobs(ctx) // one read for every row; a failed read shows no job
	for _, ev := range vs.Volumes {
		r := envui.VolumeRow{Name: ev.Slug, Size: "size unknown", MountedBy: strings.Join(ev.MountedBy, ", "), Owner: ev.OwnedBy}
		if ev.SizeBytes >= 0 {
			r.Size = render.Size(ev.SizeBytes)
		}
		if edit && ev.OwnedBy == "" {
			r.Remove = volume.DeleteConfirm(ev.Slug, base+"/volumes/"+ev.ID+"/remove", "#"+comp.DrawerRoot, dests[ev.ID])
			r.Remove.Quiet, r.Remove.Label = true, "Remove volume "+ev.Slug
			r.Remove.Vals = `{"open":"volumes"}`
		}
		// A delete that backs up first runs as a job: its progress, and why it
		// failed, show on the row.
		if j := dataJobs[ev.ID]; j.ID != "" && j.Kind == "volume-delete" {
			jv := render.DataJobView(ctx, h.orch, page, j)
			r.Job = &jv
		}
		v.Rows = append(v.Rows, r)
	}
	return v
}

// anyChanged is true when this rung sets any knob; cascadeRows marks them.
func anyChanged(rows []comp.SettingRowView) bool {
	for _, r := range rows {
		if r.Changed {
			return true
		}
	}
	return false
}

// below is the name of the rung under id on the ladder (bottom first); ""
// for the bottom rung.
func below(es []service.Environment, id string) string {
	for i, e := range es {
		if e.ID == id && i > 0 {
			return es[i-1].Name
		}
	}
	return ""
}

// exitOf is the first exit of the ladder; "" = the env's own uplink.
func exitOf(rs []service.PlacementRung) string {
	if len(rs) == 0 || rs[0].Own {
		return ""
	}
	return rs[0].Name
}

// varCounts is how many variables this env's own grid sets, and how many
// of them are secret.
// ponytail: reads the grid a second time beside h.vars; share it if the
// Settings tab gets slow.
func (h *handler) varCounts(c *echo.Context, s service.Scope, es []service.Environment) (set, secret int, err error) {
	ctx := c.Request().Context()
	cs, _, err := h.colsIn(ctx, s, es)
	if err != nil {
		return 0, 0, err
	}
	g, err := h.grid(ctx, cs, can(c, s, "variable.write"), false)
	if err != nil {
		return 0, 0, err
	}
	for _, gr := range g.Groups {
		for _, r := range gr.Rows {
			if !slices.ContainsFunc(r.Cells, func(c vars.Cell) bool { return c.Set }) {
				continue
			}
			set++
			if r.Secret {
				secret++
			}
		}
	}
	return set, secret, nil
}

// lockView: a PR env has no lock; a tiered env shows its tier's.
func (h *handler) lockView(c *echo.Context, cd card, base string) (envui.LockView, error) {
	e := cd.s.Env
	v := envui.LockView{Show: e.Type == "static", Locked: e.Locked, Name: e.Slug, Tiers: "/" + cd.s.Org.Slug + "?drawer=org:" + cd.s.Org.ID}
	if !v.Show {
		return v, nil
	}
	if can(c, cd.s, "env.lock") {
		v.Base = base + "/lock"
	}
	ts, err := h.orch.Tiers(c.Request().Context(), cd.s.Org.ID)
	for _, t := range ts {
		if t.Slug == e.Slug {
			v.Tiered, v.Locked = true, t.Locked
		}
	}
	return v, err
}

func (h *handler) envAction(tab string, do func(*echo.Context, card) (string, error)) echo.HandlerFunc {
	return func(c *echo.Context) error {
		cd, _ := h.cardOf(c, "env")
		note, err := do(c, cd)
		if err == nil && hamrmw.ResponseCommitted(c) {
			return nil
		}
		return h.after(c, cd, tab, note, err)
	}
}

func (h *handler) mountEnv(site *echo.Group, a *middleware.Access) {
	e := "/:org/:stack/:env/-/drawer"
	site.GET(e, h.drawerRoute("env"), a.Require("org.read"))
	write := a.Require("env.write")
	stackURL := func(cd card) string { return "/" + cd.s.Org.Slug + "/" + cd.s.Stack.Slug }
	site.POST(e+"/rename", h.envAction("settings", func(c *echo.Context, cd card) (string, error) {
		ctx := c.Request().Context()
		err := h.orch.JoinsLockedTier(ctx, middleware.Principal(c), cd.s.Stack.ID, c.FormValue("name"), cd.s.Env.Slug)
		if err != nil {
			return "", err
		}
		en, warn, _, err := h.orch.RenameEnvMove(ctx, middleware.Principal(c), cd.s.Env.ID, c.FormValue("name"), c.FormValue("confirm"))
		if err != nil {
			return "", err
		}
		return renamed(c, en.Name, warn, urlOf(cd.s), stackURL(cd)+"/"+en.Slug, stackURL(cd), "drawer=env:"+en.ID+"&tab=settings&open=general")
	}), write)
	site.POST(e+"/from", h.envAction("settings", func(c *echo.Context, cd card) (string, error) {
		_, err := h.orch.SetEnvFrom(
			c.Request().Context(),
			cd.s.Env.ID,
			c.FormValue("from"),
			c.FormValue("branch"),
			c.FormValue("auto") != "",
		)
		return "Saved.", err
	}), write)
	site.POST(e+"/color", h.envAction("settings", func(c *echo.Context, cd card) (string, error) {
		_, err := h.orch.SetEnvColor(c.Request().Context(), cd.s.Env.ID, c.FormValue("color"))
		return "Saved.", err
	}), write)
	site.POST(e+"/lock", func(c *echo.Context) error {
		cd, _ := h.cardOf(c, "env")
		_, err := h.orch.SetEnvLock(c.Request().Context(), cd.s.Env.ID, c.FormValue("locked") != "")
		return h.after(c, cd, cmp.Or(c.FormValue("tab"), "settings"), "Saved.", err)
	}, a.Require("env.lock"))
	site.POST(e+"/network-upgrade", h.envAction("settings", func(c *echo.Context, cd card) (string, error) {
		_, err := h.orch.UpgradeEnvNetworks(c.Request().Context(), middleware.Principal(c), cd.s.Env.ID)
		return "Upgrading. The tiles restart once.", err
	}), a.Require("tile.write"))
	site.POST(e+"/order", h.envAction("settings", func(c *echo.Context, cd card) (string, error) {
		form, _ := c.FormValues()
		return "Saved.", h.orch.ReorderEnvs(c.Request().Context(), cd.s.Stack.ID, form["ids"])
	}), write)
	// the review of one release for this env as a page of its own: the
	// drawer's own builder and actions (they swap #drawer-view, which the
	// page holds), on a page of their own
	site.GET("/:org/:stack/:env/-/releases/:release", func(c *echo.Context) error {
		cd, _ := h.cardOf(c, "env")
		d, err := h.render(c, cd, cd.frame("releases"))
		if err != nil {
			return middleware.HTTPError(err)
		}
		return render.Page(c, http.StatusOK, "Release review", d)
	}, a.LoginFirst(), a.Require("org.read"))
	// the release as a dialog over the page (the release modal): the env's
	// own plan for it, Promote when it waits and is clean. The route above
	// stays the full review.
	site.GET("/:org/:stack/:env/-/releases/:release/dialog", func(c *echo.Context) error {
		cd, _ := h.cardOf(c, "env")
		d, err := h.orch.ReleaseDetail(c.Request().Context(), middleware.Principal(c), cd.s.Stack.ID, cd.s.Env.ID, c.Param("release"))
		if err != nil {
			return middleware.HTTPError(err)
		}
		who, _ := h.who(c.Request().Context(), cd.s.Org.ID)
		return respond.HTML(c, http.StatusOK, comp.ReleaseModal(render.ReleaseModalOf(d, urlOf(cd.s), canStack(c, cd.s, "env.write"), c.QueryParam("on") == "waiting", who)))
	}, a.LoginFirst(), a.Require("org.read"))
	site.POST(e+"/promote/:release", h.envAction("releases", func(c *echo.Context, cd card) (string, error) {
		j, err := h.orch.PromoteTicked(c.Request().Context(), middleware.Principal(c), cd.s.Env.ID, c.Param("release"), render.ApproveOpts(c).Ticked, c.FormValue("confirm"))
		if err != nil {
			return "", err
		}
		c.Set(jobKey, queued{job: j, page: urlOf(cd.s)})
		return "Queued: the job below follows it.", nil
	}), write)
	site.POST(e+"/promote/:release/move", h.envAction("releases", h.startMoveAndPromote), a.Require("placement.write"))
	site.POST(e+"/promote/:release/secret", h.envAction("releases", func(c *echo.Context, cd card) (string, error) {
		return "Saved.", h.fillPromoteGap(c, cd.s.Env.ID, c.Param("release"))
	}), write)
	site.POST(e+"/sync/:from", h.envAction("sync", func(c *echo.Context, cd card) (string, error) {
		form, _ := c.FormValues()
		j, err := h.orch.EnvSync(c.Request().Context(), cd.s.Env.ID, c.Param("from"), form["keep"], c.FormValue("sig"))
		if msg, ok := refused(err); err != nil && ok && c.FormValue("bar") != "" {
			// the bar has no drawer to show the refusal in: back to the
			// review, re-planned, with the reason as a flash
			hamrmw.SetFlash(c, msg, hamrmw.FlashError)
			return redirect(c, urlOf(cd.s)+"?drawer=env:"+cd.s.Env.ID+"&tab=sync&"+syncQ{from: c.Param("from"), drop: dropList(c.FormValue("drop"))}.query())
		}
		if err != nil {
			return "", err
		}
		// the full page leaves the review (a ?job= page draws none: no tags,
		// ghosts or bar, the stream back); sync= only names the drawer's source
		return redirect(c, urlOf(cd.s)+"?drawer=env:"+cd.s.Env.ID+"&tab=sync&sync="+c.Param("from")+"&job="+j.ID)
	}), write)
	site.POST(e+"/volumes", h.envAction("settings", func(c *echo.Context, cd card) (string, error) {
		sp := service.EnvVolumeSpec{Name: c.FormValue("volume"), Cron: c.FormValue("schedule")}
		var err error
		if sp.CapMB, err = optInt64(c.FormValue("max_size_mb"), "max_size_mb"); err != nil {
			return "", err
		}
		var keep *int64
		if keep, err = optInt64(c.FormValue("keep"), "keep"); err != nil {
			return "", err
		}
		if keep != nil {
			sp.Keep = int(*keep)
		} else if sp.Cron != "" {
			sp.Keep = 7 // as the schedule form's default
		}
		v, adopted, err := h.orch.CreateEnvVolume(c.Request().Context(), cd.s.Env.ID, sp)
		if adopted {
			return "Added " + v.Slug + " back, with the data it had.", err
		}
		return "Added " + v.Slug + ".", err
	}), write)
	site.POST(e+"/volumes/:volume/remove", h.envAction("settings", func(c *echo.Context, cd card) (string, error) {
		j, err := h.orch.RemoveEnvVolume(c.Request().Context(), cd.s.Env.ID, c.Param("volume"), c.FormValue("backup") == "on")
		if j.ID != "" {
			return "Backing up, then deleting the volume.", err
		}
		return "Volume deleted.", err
	}), write)
	site.POST(e+"/settings", h.saveRung(
		"env",
		func(s service.Scope) string { return s.Env.Settings },
		func(ctx context.Context, s service.Scope, blob string) error {
			_, err := h.orch.SetEnvSettings(ctx, s.Env.ID, blob)
			return err
		},
	), write)
	site.POST(e+"/logs/purge", h.envAction("logs", func(c *echo.Context, cd card) (string, error) {
		return "Logs deleted.", h.orch.PurgeLogs(c.Request().Context(), cd.s)
	}), a.Require("env.logs.purge"))
	site.POST(e+"/delete", h.envAction("settings", func(c *echo.Context, cd card) (string, error) {
		if err := h.orch.DeleteEnv(c.Request().Context(), cd.s.Env.ID); err != nil {
			return "", err
		}
		return redirect(c, stackURL(cd))
	}), write)
}

// optInt64 reads an optional whole-number field; empty is nil.
func optInt64(s, field string) (*int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return nil, errs.Invalidf(field, "Give a whole number.")
	}
	return &n, nil
}
