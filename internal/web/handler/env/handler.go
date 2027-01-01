// Package env is the env canvas's routes that are not the canvas itself:
// the env-level drawers and dialogs (operated instance, slice tile, volume,
// proxy, create tile, rollback) and the drawers' job stream. Every handler is one verb call and a
// view struct.
package env

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"maps"
	"mime/multipart"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	hamrmw "github.com/FyrmForge/hamr/pkg/middleware"
	"github.com/FyrmForge/hamr/pkg/respond"
	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/api/stream/wire"
	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	comp "github.com/FyrmForge/stackr/internal/ui/components"
	"github.com/FyrmForge/stackr/internal/ui/dialog"
	envui "github.com/FyrmForge/stackr/internal/ui/drawer/env"
	"github.com/FyrmForge/stackr/internal/ui/drawer/instance"
	"github.com/FyrmForge/stackr/internal/ui/drawer/outbound"
	"github.com/FyrmForge/stackr/internal/ui/drawer/proxy"
	"github.com/FyrmForge/stackr/internal/ui/drawer/slice"
	"github.com/FyrmForge/stackr/internal/ui/drawer/volume"
	"github.com/FyrmForge/stackr/internal/web/render"
)

type handler struct {
	orch *service.Orchestrator
	memo overviewMemo // the instance drawers' shared overview reads
}

func NewHandler(orch *service.Orchestrator) *handler {
	return &handler{orch: orch}
}

func scope(c *echo.Context) service.Scope {
	return middleware.ScopeOf(c)
}

// Mount registers the env's drawers and dialogs on g, under the env
// page's "/-/" (never a slug). The env stream is the canvas's.
func (h *handler) Mount(g *echo.Group, a *middleware.Access) {
	e := "/:org/:stack/:env/-"
	stream.GET(g, e+"/jobs/:job/events", wire.Job, h.JobEvents, a.Require("deployment.read"))
	logPage := func(c *echo.Context) error { return render.JobLogPage(c, h.orch, render.EnvURL(c)) }
	g.GET(e+"/jobs/:job", logPage, a.Require("deployment.read"))
	g.GET(e+"/jobs/:job/log", logPage, a.Require("deployment.read"))
	g.POST(e+"/rollback/:release", h.Rollback, a.Require("env.write"))
	g.GET(e+"/new-tile", h.NewTile, a.Require("tile.write"))
	g.POST(e+"/new-tile", h.CreateTile, a.Require("tile.write"))
	g.GET(e+"/instances/:tile", h.Instance, a.Require("tile.read"))
	stream.GET(g, e+"/instances/:tile/metrics/events", wire.Metrics, h.InstanceMetricsEvents, a.Require("tile.read"))
	stream.GET(g, e+"/instances/:tile/live", wire.Drawer, h.InstanceLive, a.Require("tile.read"))
	g.GET(e+"/instances/:tile/observe", h.InstanceObserve, a.Require("tile.read"))
	g.POST(e+"/instances/:tile/deploy", h.instanceJob("deploy queued", h.orch.Deploy), a.Require("tile.write"))
	g.POST(e+"/instances/:tile/stop", h.instanceJob("stop queued", h.orch.StopTile), a.Require("tile.write"))
	g.POST(e+"/instances/:tile/delete", h.InstanceDelete, a.Require("tile.write"))
	g.POST(e+"/instances/:tile/rename", h.InstanceRename, a.Require("tile.write"))
	g.POST(e+"/instances/:tile/pitr", h.PITR, a.Require("tile.write"))
	g.POST(e+"/instances/:tile/restore", h.InstanceRestore, a.Require("tile.write"))
	g.POST(e+"/instances/:tile/accept-restore", h.InstancePromote, a.Require("tile.write"))
	g.POST(e+"/instances/:tile/allow", h.Allow, a.Require("operated.allow"))
	g.POST(e+"/instances/:tile/env-pairs", h.EnvPairs, a.Require("tile.write"))
	g.POST(e+"/instances/:tile/settings", h.PGSettings, a.Require("tile.write"))
	g.POST(e+"/instances/:tile/version", h.PGUpdate, a.Require("tile.write"))
	g.POST(e+"/instances/:tile/major", h.PGMajor, a.Require("tile.write"))
	g.POST(e+"/instances/:tile/rollback-upgrade", h.PGMajorRollback, a.Require("tile.write"))
	g.POST(e+"/instances/:tile/sync", h.PGSync, a.Require("tile.write"))
	g.POST(e+"/instances/:tile/switchover", h.Switchover, a.Require("placement.write"))
	g.POST(e+"/instances/:tile/switchover-abort", h.AbortSwitchover, a.Require("tile.write"))
	g.POST(e+"/instances/:tile/standby-fence", h.FenceStandby, a.Require("tile.write"))
	g.POST(e+"/instances/:tile/standby-add", h.AddStandby, a.Require("placement.write"))
	g.POST(e+"/instances/:tile/standby-remove", h.RemoveStandby, a.Require("tile.write"))
	g.POST(e+"/instances/:tile/standby-rebuild", h.RebuildStandby, a.Require("tile.write"))
	g.POST(e+"/instances/:tile/failover", h.PromoteStandby, a.Require("placement.write"))
	g.POST(e+"/instances/:tile/memory", h.PGMemory, a.Require("tile.write"))
	g.POST(e+"/instances/:tile/extensions", h.PGExt, a.Require("tile.write"))
	g.POST(e+"/instances/:tile/extensions/plan", h.PGExtPlan, a.Require("tile.write"))
	g.POST(e+"/instances/:tile/extensions/apply", h.PGExtApply, a.Require("tile.write"))
	g.GET(e+"/slices/:tile", h.Slice, a.Require("tile.read"))
	stream.GET(g, e+"/slices/:tile/live", wire.Drawer, h.SliceLive, a.Require("tile.read"))
	g.POST(e+"/slices/:tile/extensions", h.SliceExtensions, a.Require("tile.write"))
	g.POST(e+"/slices/:tile/default-access", h.SliceDefaultAccess, a.Require("tile.write"))
	g.POST(e+"/slices/:tile/access", h.SliceAccess, a.Require("tile.write"))
	g.POST(e+"/slices/:tile/url", h.SliceURL, a.Require("tile.write"))
	g.POST(e+"/slices/:tile/on-remove", h.SliceOnRemove, a.Require("tile.write"))
	g.POST(e+"/slices/:tile/bucket", h.SliceBucket, a.Require("tile.write"))
	g.POST(e+"/slices/:tile/restore", h.SliceRestore, a.Require("tile.write"))
	g.GET(e+"/slices/:tile/usage", h.SliceUsage, a.Require("tile.read"))
	g.POST(e+"/slices/:tile/delete", h.SliceDelete, a.Require("tile.write"))
	g.POST(e+"/slices/:tile/branch", h.SliceBranch, a.Require("tile.write"))
	g.POST(e+"/slices/:tile/rename", h.SliceRename, a.Require("tile.write"))
	g.GET(e+"/volumes/:volume", h.Volume, a.Require("org.read"))
	g.POST(e+"/volumes/:volume/mount", h.MountVolume, a.Require("tile.write"))
	g.POST(e+"/volumes/:volume/backup", h.BackupNow, a.Require("backup.write"))
	g.POST(e+"/volumes/:volume/schedules", h.AddSchedule, a.Require("backup.write"))
	g.POST(e+"/volumes/:volume/schedules/:schedule", h.SaveSchedule, a.Require("backup.write"))
	g.POST(e+"/volumes/:volume/schedules/:schedule/delete", h.DeleteSchedule, a.Require("backup.write"))
	g.POST(e+"/volumes/:volume/restore", h.Restore, a.Require("backup.write"))
	g.POST(e+"/volumes/:volume/delete", h.DeleteVolume, a.Require("tile.write"))
	g.POST(e+"/volumes/:volume/wipe", h.WipeVolume, a.Require("tile.write"))
	g.POST(e+"/volumes/:volume/restore-volume", h.RestoreVolume, a.Require("tile.write"))
	g.POST(e+"/volumes/:volume/cap/stage", h.CapStage, a.Require("tile.write"))
	g.POST(e+"/volumes/:volume/cap", h.SetCap, a.Require("tile.write"))
	g.POST(e+"/volumes/:volume/move/plan", h.MoveToDiskPlan, a.Require("tile.write"))
	g.POST(e+"/volumes/:volume/move", h.MoveToDisk, a.Require("tile.write"))
	g.POST(e+"/volumes/:volume/discard-copy", h.DiscardCopy, a.Require("tile.write"))
	g.POST(e+"/volumes/:volume/discard-object", h.DiscardObject, a.Require("tile.write"))
	g.GET(e+"/proxy", h.Proxy, a.Require("tile.read"))
	g.GET(e+"/internet", h.Internet, a.Require("tile.read"))
	g.POST(e+"/proxy/recheck", h.ProxyRecheck, a.Require("domain.write"))
	g.GET(e+"/logs", h.Logs, a.Require("tile.read"))
	g.GET(e+"/dns-banner", h.DNSBanner, a.Require("tile.read"))
}

// refused is an action's error as the drawer shows it; a real failure
// goes to the error page instead (ok false).
func refused(err error) (msg string, status int, fail error) {
	if err == nil {
		return "", http.StatusOK, nil
	}
	msg, ok := render.Refused(err)
	if !ok {
		return "", 0, middleware.HTTPError(err)
	}
	return msg, http.StatusUnprocessableEntity, nil
}

// GET …/-/jobs/:job/events
func (h *handler) JobEvents(c *echo.Context) error {
	return render.JobStream(c, h.orch, render.EnvURL(c))
}

// POST …/-/rollback/:release answers with the job's live status for
// the caller's target.
func (h *handler) Rollback(c *echo.Context) error {
	j, err := h.orch.PromoteTicked(c.Request().Context(), middleware.Principal(c), scope(c).Env.ID, c.Param("release"), nil, c.FormValue("confirm")) // a rollback is a promote: the code of the sites it opens rides along
	if err != nil {
		return middleware.HTTPError(err)
	}
	return respond.HTML(c, http.StatusOK, comp.JobStatus(render.JobView(render.EnvURL(c), j)))
}

// ---- create tile ----

// engineNames is the engines the org may create, the built-in ones and the
// outside ones shared with it, with the label of each imported one.
func (h *handler) engineNames(c *echo.Context) (names []string, labels, notes map[string]string, err error) {
	infos, err := h.orch.EnginesFor(c.Request().Context(), scope(c).Org.ID)
	if err != nil {
		return nil, nil, nil, err
	}
	labels, notes = map[string]string{}, map[string]string{}
	for _, i := range infos {
		names = append(names, i.Name)
		if i.Label != "" {
			labels[i.Name] = i.Label
		}
		if i.Note != "" {
			notes[i.Name] = i.Note
		}
	}
	return names, labels, notes, nil
}

func createView(c *echo.Context, engines []string, labels, notes map[string]string) dialog.CreateTileView {
	v := dialog.CreateTileView{
		Action:     render.EnvURL(c) + "/-/new-tile",
		What:       c.FormValue("what"),
		From:       c.FormValue("from"),
		Runs:       c.FormValue("runs"),
		Name:       c.FormValue("name"),
		Image:      c.FormValue("image_ref"),
		GitURL:     c.FormValue("git_url"),
		Schedule:   c.FormValue("schedule"),
		Trigger:    c.FormValue("trigger"),
		Engine:     c.FormValue("engine"),
		Command:    c.FormValue("command"),
		Provision:  c.FormValue("provision_from"),
		Access:     c.FormValue("default_access"),
		Port:       c.FormValue("port"),
		AutoDomain: c.FormValue("auto_domain") != "",
		Domain:     c.FormValue("domain"),
		Volumes:    c.FormValue("volumes"),
		Env:        c.FormValue("env"),
		FromFile:   scope(c).Stack.ConfigRepo != "",
		Major:      c.FormValue("major"),
	}
	if c.Request().Method == http.MethodGet { // a post lands on the step holding its refusal
		v.Step, _ = strconv.Atoi(c.FormValue("step"))
	}
	// a link or script naming the kind itself (source=cron) answers the questions
	switch src := c.FormValue("source"); src {
	case "operated":
		v.What = "database"
	case "slice":
		v.What = "slice"
	case "image", "service", "cron", "function":
		v.What, v.From, v.Runs = "app", "image", src
		if src == "service" || v.GitURL != "" {
			v.From = "repo"
		}
		if src == "image" || src == "service" {
			v.Runs = "service"
		}
	}
	if v.What != "database" && v.What != "slice" {
		v.What = "app"
	}
	if v.Engine == "" {
		v.Engine = service.DefaultEngine
	}
	v.Engines, v.EngineLabels, v.EngineNotes, v.Picked = engines, labels, notes, v.Engine
	if !slices.Contains(engines, v.Picked) { // draws as the default; Engine keeps what was sent, so the create refuses it
		v.Picked = service.DefaultEngine
	}
	// an imported engine has no version or dump fields: only built-ins read them
	if e, ok := service.DescribeEngine(v.Picked); ok && slices.Contains(service.EngineNames(), v.Picked) {
		v.Versioned, v.Seed = e.Versioned, e.Seed
	}
	for _, m := range slices.Backward(service.PGMajors()) { // newest first
		v.Majors = append(v.Majors, dialog.Option{Value: strconv.Itoa(m), Label: strconv.Itoa(m)})
	}
	return v
}

// GET …/-/new-tile: the form, or it again on another step or answer (the
// dialog re-sends what was typed).
func (h *handler) NewTile(c *echo.Context) error {
	if ok, err := render.ToShellTab(c, "", "", ""); ok { // no link of its own: the env page
		return err
	}
	cs, err := h.orch.ConnectedConnectors(c.Request().Context(), scope(c).Org.ID)
	if err != nil {
		return middleware.HTTPError(err)
	}
	engines, labels, notes, err := h.engineNames(c)
	if err != nil {
		return middleware.HTTPError(err)
	}
	v := createView(c, engines, labels, notes)
	var hosts []string
	for _, x := range cs {
		if !slices.Contains(hosts, x.Host) {
			hosts = append(hosts, x.Host)
		}
	}
	v.Hosts = strings.Join(hosts, ", ")
	return respond.HTML(c, http.StatusOK, dialog.CreateTile(v))
}

// POST …/-/new-tile creates the tile and opens its drawer on the env
// page; a refusal re-renders the form with the field marked (422). A
// operated tile may carry a dump (multipart "dump"), past the body limit.
func (h *handler) CreateTile(c *echo.Context) error {
	lim, err := h.orch.SeedLimit(c.Request().Context())
	if err != nil {
		lim = 0 // no room: a dump is refused below; the other kinds carry only form fields
	}
	middleware.UnlimitBody(c, lim+1<<20) // the dump and the form's other fields
	engines, labels, notes, err := h.engineNames(c)
	if err != nil {
		return middleware.HTTPError(err)
	}
	if perr := c.Request().ParseMultipartForm(32 << 20); errors.As(perr, new(*http.MaxBytesError)) {
		// Go drops every field of a form whose body overruns the cap, so the
		// create below would read an empty name; say what went wrong instead.
		v := createView(c, engines, labels, notes)
		v.What = "database"
		v.Errors = map[string]string{"dump": "That dump is larger than this server takes."}
		return respond.HTML(c, http.StatusUnprocessableEntity, dialog.CreateTile(v))
	}
	v, s := createView(c, engines, labels, notes), scope(c)
	// a step (Next, Back, a pick, Enter before the review) redraws and creates nothing
	if to, step := c.FormValue("to"), c.FormValue("step"); to != "" || (step != "" && !v.Final(atoiOr(step, 1))) {
		v.Step = atoiOr(to, atoiOr(step, 1)+1)
		return respond.HTML(c, http.StatusOK, dialog.CreateTile(v))
	}
	kind := service.TileKindFor(v.What, v.From, v.Runs)
	t := service.Tile{
		StackID:       s.Stack.ID,
		EnvironmentID: s.Env.ID,
		Name:          v.Name,
		Kind:          kind,
	}
	port, _ := strconv.Atoi(strings.TrimSpace(v.Port))
	basics := service.TileBasics{
		Port:       port,
		Env:        v.Env,
		Volumes:    v.Volumes,
		AutoDomain: v.AutoDomain,
		Domain:     v.Domain,
		Deploy:     c.FormValue("deploy") != "",
	}
	err = nil // the seed limit's miss was handled above
	if strings.TrimSpace(v.Port) != "" && port <= 0 {
		err = errs.Invalidf("port", "Port is a number.")
	}
	major, _ := strconv.Atoi(v.Major) // empty or odd = the newest
	switch kind {
	case "operated":
		fh, ferr := c.FormFile("dump")
		switch {
		case errors.As(ferr, new(*http.MaxBytesError)):
			err = errs.TooLarge{Msg: "That dump is larger than this server takes."}
		case ferr == nil && fh.Filename != "": // an empty file is refused, not dropped
			t, err = h.createFromDump(c, t, v.Engine, major, fh)
		default:
			t, err = h.orch.CreateOperatedTile(c.Request().Context(), t, v.Engine, major)
		}
	case "slice":
		t, err = h.orch.CreateSliceTile(c.Request().Context(), s.Env.ID, v.Name, v.Provision, v.Access, nil)
	default:
		if v.From == "repo" && kind != "image" {
			t.GitURL = v.GitURL
		} else {
			t.ImageRef = v.Image
		}
		t.Schedule = v.Schedule
		t.Trigger = v.Trigger
		t.Command = v.Command
		if err == nil {
			err = basics.Apply(&t)
		}
		if err == nil {
			t, err = h.orch.CreateTile(c.Request().Context(), t)
		}
	}
	if err != nil {
		msg, ok := render.Refused(err)
		if !ok {
			return middleware.HTTPError(err)
		}
		v.Errors = map[string]string{}
		var over []string // a field the form does not show
		for field, m := range render.FieldErrs(render.AsFields(err, map[string]string{"image": "image_ref"})) {
			if slices.Contains(createFields, field) {
				v.Errors[field] = m
			} else {
				over = append(over, field+": "+m)
			}
		}
		slices.Sort(over)
		if len(v.Errors) == 0 && len(over) == 0 {
			over = []string{msg}
		}
		if len(over) > 0 {
			v.Errors["general"] = strings.Join(over, " ")
		}
		return respond.HTML(c, http.StatusUnprocessableEntity, dialog.CreateTile(v))
	}
	tab := "status"
	if t.Kind == "slice" {
		tab = slice.Tabs[0]
	}
	if err := h.orch.FinishTile(c.Request().Context(), t, basics); err != nil { // the tile exists: say what did not follow
		said := "Created " + t.Name + ", but the domain or first deploy did not go through."
		if msg, ok := render.Refused(err); ok {
			said = "Created " + t.Name + ", but " + strings.ToLower(strings.TrimRight(msg, ".")) + "."
		} else {
			slog.WarnContext(c.Request().Context(), "finish tile", "tile", t.ID, "err", err)
		}
		hamrmw.SetFlash(c, said, hamrmw.FlashInfo)
	}
	c.Response().Header().Set("HX-Redirect", render.EnvURL(c)+"?drawer="+t.ID+"&tab="+tab)
	return c.NoContent(http.StatusOK)
}

func atoiOr(s string, d int) int {
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	return d
}

// createFromDump is an operated tile seeded from the uploaded dump; the
// upload outlives the request timeout, so the verb runs without it.
func (h *handler) createFromDump(c *echo.Context, t service.Tile, engine string, major int, fh *multipart.FileHeader) (service.Tile, error) {
	f, err := fh.Open()
	if err != nil {
		return t, err
	}
	defer func() { _ = f.Close() }()
	out, _, err := h.orch.CreateOperatedTileFromDump(context.WithoutCancel(c.Request().Context()), t, engine, "", major, f)
	return out, err
}

// createFields are the fields the create form marks; another field's
// refusal shows over the form.
var createFields = []string{
	"name",
	"major",
	"image_ref",
	"git_url",
	"schedule",
	"command",
	"port",
	"volumes",
	"env",
	"domains",
	"engine",
	"provision_from",
	"default_access",
	"dump",
}

// ---- operated instance ----

// GET …/-/instances/:tile?tab=
func (h *handler) Instance(c *echo.Context) error {
	if ok, err := render.ToShell(c, scope(c).Tile.ID); ok {
		return err
	}
	return h.instance(c, c.QueryParam("tab"), "", nil, instance.SettingsView{})
}

// instanceJob is a header action (deploy, stop, delete) answered with
// the instance's Overview.
func (h *handler) instanceJob(note string, f func(context.Context, string) (service.Job, error)) echo.HandlerFunc {
	return func(c *echo.Context) error {
		_, err := f(c.Request().Context(), scope(c).Tile.ID)
		return h.instance(c, "slices", note, err, instance.SettingsView{})
	}
}

// POST …/-/instances/:tile/delete: queued, the drawer goes back to its env.
func (h *handler) InstanceDelete(c *echo.Context) error {
	if _, err := h.orch.DeleteTile(c.Request().Context(), scope(c).Tile.ID); err != nil {
		// the refusal under the Delete row, the drawer kept open on it
		if msg, ok := render.Refused(err); ok {
			return h.instance(c, "settings", "", nil, instance.SettingsView{Open: "delete", Errors: map[string]string{"delete": msg}})
		}
		return h.instance(c, "settings", "", err, instance.SettingsView{})
	}
	return deleting(c)
}

// POST …/-/instances/:tile/rename: the new name; its slices follow.
func (h *handler) InstanceRename(c *echo.Context) error {
	note, err := h.rename(c)
	typed := strings.TrimSpace(c.FormValue("name"))
	return h.savedNote(c, "name", note, err, instance.SettingsView{Name: &typed})
}

// POST …/-/slices/:tile/rename
func (h *handler) SliceRename(c *echo.Context) error {
	note, err := h.rename(c)
	return h.slice(c, note, err)
}

// rename renames the scope's tile; the drawer then reads it by its new slug.
func (h *handler) rename(c *echo.Context) (string, error) {
	t, warn, err := h.orch.RenameTile(c.Request().Context(), scope(c).Tile.ID, strings.TrimSpace(c.FormValue("name")))
	if err != nil {
		return "", err
	}
	*scope(c).Tile = t
	return strings.Join(append([]string{"Saved."}, warn...), " "), nil
}

// POST …/-/instances/:tile/pitr: days, 0 = off. One restart of the database.
func (h *handler) PITR(c *echo.Context) error {
	days, err := strconv.Atoi(strings.TrimSpace(c.FormValue("days")))
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "days is a number")
	}
	note := "restarting to start archiving"
	if days <= 0 {
		note = "restarting to stop archiving"
	}
	_, _, err = h.orch.SetPITR(c.Request().Context(), scope(c).Tile.ID, days)
	return h.instance(c, "backups", note, err, instance.SettingsView{})
}

// atUTC turns a datetime-local value (UTC, with or without seconds) into
// RFC3339 for the service. Anything else, RFC3339 or latest, passes through
// for the service to judge.
func atUTC(s string) string {
	s = strings.TrimSpace(s)
	for _, l := range []string{"2006-01-02T15:04:05", "2006-01-02T15:04"} {
		if t, err := time.ParseInLocation(l, s, time.UTC); err == nil {
			return t.Format(time.RFC3339)
		}
	}
	return s
}

// POST …/-/instances/:tile/restore: at, a time or latest. A new instance next
// to this one, which is not touched.
func (h *handler) InstanceRestore(c *echo.Context) error {
	at := c.FormValue("at") // the Latest button
	if strings.TrimSpace(at) == "" {
		at = c.FormValue("time")
	}
	cand, _, err := h.orch.RestoreInstance(c.Request().Context(), middleware.Principal(c), scope(c).Tile.ID, atUTC(at))
	return h.instance(c, "backups", "restoring into "+cand.Slug, err, instance.SettingsView{})
}

// POST …/-/instances/:tile/accept-restore: this restored copy's data goes
// under the instance it was restored from.
func (h *handler) InstancePromote(c *echo.Context) error {
	_, err := h.orch.PromoteRestore(c.Request().Context(), middleware.Principal(c), scope(c).Tile.ID)
	return h.instance(c, "backups", "promoting: the instance restarts on the restored data", err, instance.SettingsView{})
}

// POST …/-/instances/:tile/allow: the whole list (allow, repeated) plus
// add, one more pattern. Blank entries are dropped.
func (h *handler) Allow(c *echo.Context) error {
	form, err := c.FormValues()
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	add := strings.TrimSpace(form.Get("add"))
	list := nonBlank(append(form["allow"], add))
	_, err = h.orch.SetOperatedAllow(c.Request().Context(), scope(c).Tile.ID, list)
	return h.saved(c, "allow", err, instance.SettingsView{Add: add})
}

// POST …/-/instances/:tile/env-pairs: the whole map (from and to,
// repeated in step) plus add_from → add_to, one more pair.
func (h *handler) EnvPairs(c *echo.Context) error {
	form, err := c.FormValues()
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	from := form["from"]
	to := form["to"]
	if len(from) != len(to) {
		return echo.NewHTTPError(http.StatusBadRequest, "from and to must pair up")
	}
	typed := instance.SettingsView{
		AddFrom: strings.TrimSpace(form.Get("add_from")),
		AddTo:   form.Get("add_to"),
	}
	pairs := map[string]string{}
	for i := range from {
		pairs[from[i]] = to[i]
	}
	if typed.AddFrom != "" {
		pairs[typed.AddFrom] = typed.AddTo
	} else if form.Get("adding") != "" { // Add with nothing typed; a remove posts no adding
		return h.saved(c, "env_pairs", errs.Invalidf("env_pairs", "Name the consumer env to pair."), typed)
	}
	_, err = h.orch.SetOperatedEnvPairs(c.Request().Context(), scope(c).Tile.ID, pairs)
	return h.saved(c, "env_pairs", err, typed)
}

// saved answers a Settings form: a refusal of its own field shows under
// the form with what was typed (422), any other over the drawer.
func (h *handler) saved(c *echo.Context, field string, err error, typed instance.SettingsView) error {
	return h.savedNote(c, field, "Saved.", err, typed)
}

// savedNote is saved with its own note.
func (h *handler) savedNote(c *echo.Context, field, note string, err error, typed instance.SettingsView) error {
	var form instance.SettingsView
	if err != nil {
		form = typed
	}
	if inv, ok := errs.IsInvalid(err); ok && inv.Field == field {
		form.Errors = map[string]string{field: inv.Msg}
		err = nil
	}
	form.Open = map[string]string{"allow": "allow", "env_pairs": "pairs", "name": "general", "settings": "postgres", "memory": "postgres"}[field] // the row saved stays open
	return h.instance(c, "settings", note, err, form)
}

func nonBlank(list []string) []string {
	out := []string{}
	for _, s := range list {
		if strings.TrimSpace(s) != "" {
			out = append(out, strings.TrimSpace(s))
		}
	}
	return out
}

// instance is the operated instance drawer on tab; each tab is one read.
// form is a Settings save's answer: what was typed and why it was refused.
func (h *handler) instance(c *echo.Context, tab, note string, actErr error, form instance.SettingsView) error {
	msg, status, fail := refused(actErr)
	if fail != nil {
		return fail
	}
	if len(form.Errors) > 0 {
		status = http.StatusUnprocessableEntity
	}
	ctx, s := c.Request().Context(), scope(c)
	t := s.Tile
	m, ps, err := h.orch.InstanceSlices(ctx, t.ID)
	if err != nil {
		return middleware.HTTPError(err)
	}
	st, err := h.orch.TileStatus(ctx, t.ID)
	if err != nil {
		return middleware.HTTPError(err)
	}
	eng, _ := service.DescribeInstance(m)
	v := instance.View{
		Node:       t.ID,
		Name:       t.Name,
		Engine:     cmp.Or(eng.Label, m.Engine),
		Imported:   m.OperatorRevisionID != nil,
		Monitoring: eng.Monitoring,
		PITR:       eng.PITR,
		Base:       render.EnvURL(c) + "/-/instances/" + t.Slug,
		Tab:        instance.Tab(tab),
		Status:     st.Word,
		Was:        st.Word,
		Running:    st.Word == "running" || st.Word == "starting", // running, logins not back yet
		ReadOnly:   !can(c, s, "tile.write"),
		Location:   s.Stack.Name + " / " + s.Env.Name,
		EnvColor:   s.Env.Color,
		Error:      msg,
	}
	v.Live = v.Base + "/live"
	if eng.Extensions {
		if u := h.orch.PGExtUpdatesOf(ctx, m); u != nil {
			v.ExtUpdates = len(u.Changes)
		}
	}
	if msg == "" && len(form.Errors) == 0 {
		v.Note = note
	}
	var body templ.Component
	switch v.Tab {
	case "logs":
		pane, running := h.logPane(c, t.Slug, st)
		body = instance.Logs(v, instance.LogsView{Running: running, Pane: pane})
	case "backups":
		vols, err := h.instanceVolumes(c, t.ID, m.ID)
		if err != nil {
			return middleware.HTTPError(err)
		}
		var bs []volume.BackupsView
		for _, vol := range vols {
			b, err := h.backups(c, vol)
			if err != nil {
				return middleware.HTTPError(err)
			}
			bs = append(bs, b)
		}
		var pv instance.PITRView
		if eng.PITR {
			if pv, err = h.pitr(c, t.ID); err != nil {
				return middleware.HTTPError(err)
			}
		}
		body = instance.Backups(v, pv, bs)
	case instance.DatabaseTab:
		if !eng.Monitoring {
			v.Tab = instance.Tabs[0]
			return h.instance(c, v.Tab, note, actErr, form)
		}
		r := comp.MetricRange(c.QueryParam("range"))
		in := service.MetricsIn{}
		in.Range, _ = time.ParseDuration(r)
		ser, err := h.orch.PGMetrics(ctx, t.ID, in)
		if err != nil {
			return middleware.HTTPError(err)
		}
		mon, err := h.orch.PGMonitor(ctx, t.ID)
		if err != nil {
			return middleware.HTTPError(err)
		}
		body = instance.Database(v, databaseView(mon, render.MetricsLive(h.orch, ser, r, v.Base+"?tab="+instance.DatabaseTab, v.Base+"/metrics/events")))
	case "settings":
		sv := settingsView(c, m, form)
		if eng.Settings {
			pv, err := h.orch.PGSettings(ctx, t.ID)
			if err != nil {
				return middleware.HTTPError(err)
			}
			sv.PG = pgView(pv, form.PG)
		}
		if eng.Extensions {
			sv.Ext = h.extForm(ctx, t.ID, form.Ext)
		}
		body = instance.Settings(v, sv)
	default:
		o := instance.OverviewView{
			Endpoint:  m.Endpoint,
			AdminUser: m.AdminUser,
		}
		// The postgres Overview bundle (pooler, members, sync, failover,
		// version, protection) goes on Replicas. An engine wanting only part
		// of it must split the bundle first.
		if eng.Replicas {
			o = h.pgLive(ctx, middleware.Principal(c), can(c, s, "placement.write"), t.ID, o)
		}
		if st.LastJob != nil {
			j := render.JobView(render.EnvURL(c), *st.LastJob)
			o.Job, o.JobWhen = &j, st.LastJob.CreatedAt
		}
		if eng.Replicas {
			o = h.pgStatic(ctx, s, t.ID, o)
		} else {
			nouns, err := h.orch.InstanceNouns(ctx, t.ID)
			if err != nil {
				return middleware.HTTPError(err)
			}
			o.Slices = sliceRows(s, ps, nouns)
		}
		if v.Observes, err = h.orch.Observes(ctx, t.ID); err != nil {
			return middleware.HTTPError(err)
		}
		if eng.Extensions {
			o = h.extsOf(ctx, t.ID, o)
		}
		body = instance.Overview(v, o)
	}
	return respond.HTML(c, status, instance.Drawer(v, body))
}

// GET …/-/instances/:tile/observe: the stats part, asked once as it opens.
func (h *handler) InstanceObserve(c *echo.Context) error {
	got, ok, err := h.orch.Observe(c.Request().Context(), scope(c).Tile.ID)
	if err != nil {
		return middleware.HTTPError(err)
	}
	values := make([]instance.Value, len(got))
	for i, x := range got {
		values[i] = instance.Value(x)
	}
	return respond.HTML(c, http.StatusOK, instance.Observed(ok, values))
}

// GET …/-/instances/:tile/metrics/events: the Database tab's new points.
func (h *handler) InstanceMetricsEvents(c *echo.Context) error {
	s, err := h.orch.PGScope(c.Request().Context(), scope(c).Tile.ID)
	if err != nil {
		return middleware.HTTPError(err)
	}
	return render.MetricsEvents(c, h.orch, s)
}

func lines(ls []service.PGLine) []instance.Line {
	out := make([]instance.Line, len(ls))
	for i, l := range ls {
		out[i] = instance.Line{Key: l.Key, Label: l.Label}
	}
	return out
}

// databaseView is the Database tab over the monitor's model.
func databaseView(p service.PGMonitor, m comp.MetricsView) instance.DatabaseView {
	d := instance.DatabaseView{
		Metrics: m,
		Sampled: p.Sampled,
		Charts:  instance.DatabaseCharts(lines(p.DBs), lines(p.Replicas), lines(p.Slots), p.Archiving),
		TopNote: p.TopError,
	}
	if p.Sampled {
		d.Headline = [][2]string{
			{"Connections", fmt.Sprintf("%d of %d", p.ConnUsed, p.ConnMax)},
			{"Oldest transaction", (time.Duration(p.OldestXactS) * time.Second).String()},
		}
	}
	for _, q := range p.Top {
		d.Top = append(d.Top, instance.QueryRow{
			Calls: strconv.FormatInt(q.Calls, 10),
			Total: (time.Duration(q.TotalMS) * time.Millisecond).String(),
			Mean:  (time.Duration(q.MeanUS) * time.Microsecond).String(),
			Rows:  strconv.FormatInt(q.Rows, 10),
			Text:  q.Text,
		})
	}
	return d
}

// POST …/-/instances/:tile/settings: a v_<name> field per listed setting
// (empty = no override of yours) and add_name/add_value, one more.
func (h *handler) PGSettings(c *echo.Context) error {
	form, err := c.FormValues()
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	set, unset := map[string]string{}, []string{}
	for k, vs := range form {
		if name, ok := strings.CutPrefix(k, "v_"); ok {
			if v := strings.TrimSpace(vs[0]); v != "" {
				set[name] = v
			} else {
				unset = append(unset, name)
			}
		}
	}
	typed := instance.SettingsView{PG: &instance.PGView{
		AddName:  strings.TrimSpace(form.Get("add_name")),
		AddValue: strings.TrimSpace(form.Get("add_value")),
	}}
	if typed.PG.AddName != "" {
		set[typed.PG.AddName] = typed.PG.AddValue
	}
	_, j, err := h.orch.SetPGSettings(c.Request().Context(), scope(c).Tile.ID, set, unset)
	note := "Saved."
	if j != nil {
		note = "Saved. The instance restarts for the changes that need it."
	}
	return h.savedNote(c, "settings", note, err, typed)
}

// POST …/-/instances/:tile/version: the instance moves to the current minor
// of its major and restarts there.
func (h *handler) PGUpdate(c *echo.Context) error {
	_, j, err := h.orch.UpdatePGVersion(c.Request().Context(), scope(c).Tile.ID)
	note := "Saved. Applies on the next deploy."
	if j != nil {
		note = "Updating. Progress shows under Last job."
	}
	return h.instance(c, "slices", note, err, instance.SettingsView{})
}

// POST …/-/instances/:tile/major: the instance moves to another postgres
// major ("to"), or with action=check only asks whether it can.
func (h *handler) PGMajor(c *echo.Context) error {
	ctx, by, id := c.Request().Context(), middleware.Principal(c), scope(c).Tile.ID
	to, err := strconv.Atoi(strings.TrimSpace(c.FormValue("to")))
	if err != nil {
		return h.instance(c, "slices", "", errs.Invalidf("to", "Pick a version."), instance.SettingsView{})
	}
	if c.FormValue("action") == "check" {
		_, err = h.orch.CheckPGUpgrade(ctx, by, id, to)
		return h.instance(c, "slices", "Checking. The answer shows here when the check ends.", err, instance.SettingsView{})
	}
	_, err = h.orch.ChangePGMajor(ctx, by, id, to)
	return h.instance(c, "slices", "Changing the version: the instance stops while the data moves.", err, instance.SettingsView{})
}

// POST …/-/instances/:tile/rollback-upgrade: back to the major before the last
// change. The instance's name must be typed: what was written since is lost.
func (h *handler) PGMajorRollback(c *echo.Context) error {
	if strings.TrimSpace(c.FormValue("confirm")) != scope(c).Tile.Name {
		return h.instance(c, "slices", "", errs.Conflictf("Type %s to confirm.", scope(c).Tile.Name), instance.SettingsView{})
	}
	_, err := h.orch.RollbackPGUpgrade(c.Request().Context(), middleware.Principal(c), scope(c).Tile.ID)
	return h.instance(c, "slices", "Rolling back: the instance stops while the old data returns.", err, instance.SettingsView{})
}

// POST …/-/instances/:tile/sync: the synchronous replication form: prefer,
// required, limit_ms and a mode_<standby id> per standby.
func (h *handler) PGSync(c *echo.Context) error {
	form, err := c.FormValues()
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	ctx, tile := c.Request().Context(), scope(c).Tile.ID
	prefer, required := form.Get("prefer") == "1", form.Get("required") == "1"
	in := service.SetSyncIn{Prefer: &prefer, Required: &required}
	if s := strings.TrimSpace(form.Get("limit_ms")); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil {
			return h.instance(c, "slices", "", errs.Invalidf("limit", "The limit is a number of ms."), instance.SettingsView{})
		}
		in.LimitMS = &n
	}
	for k, v := range form {
		if id, ok := strings.CutPrefix(k, "mode_"); ok {
			if _, err := h.orch.SetStandbySync(ctx, tile, id, v[0]); err != nil {
				return h.instance(c, "slices", "", err, instance.SettingsView{})
			}
		}
	}
	_, err = h.orch.SetSync(ctx, tile, in)
	return h.instance(c, "slices", "Saved.", err, instance.SettingsView{})
}

// POST …/-/instances/:tile/switchover: the primary moves to the standby on
// node "to" (empty = the one that replayed the most).
func (h *handler) Switchover(c *echo.Context) error {
	_, err := h.orch.Switchover(c.Request().Context(), middleware.Principal(c), scope(c).Tile.ID, strings.TrimSpace(c.FormValue("to")))
	return h.instance(c, "slices", "Switching over. The steps show under Last job.", err, instance.SettingsView{})
}

// POST …/-/instances/:tile/switchover-abort: give up a switchover stuck
// before its promote.
func (h *handler) AbortSwitchover(c *echo.Context) error {
	err := h.orch.AbortSwitchover(c.Request().Context(), scope(c).Tile.ID)
	return h.instance(c, "slices", "Switchover aborted. The old primary starts again.", err, instance.SettingsView{})
}

// POST …/-/instances/:tile/standby-fence: fence ("fenced" = 1) or unfence the
// standby "id".
func (h *handler) FenceStandby(c *echo.Context) error {
	fenced := c.FormValue("fenced") == "1"
	_, err := h.orch.FenceStandbyOf(c.Request().Context(), scope(c).Tile.ID, strings.TrimSpace(c.FormValue("id")), fenced)
	note := "Standby unfenced."
	if fenced {
		note = "Standby fenced."
	}
	return h.instance(c, "slices", note, err, instance.SettingsView{})
}

// POST …/-/instances/:tile/standby-add: a standby on node "node".
func (h *handler) AddStandby(c *echo.Context) error {
	node := strings.TrimSpace(c.FormValue("node"))
	_, err := h.orch.AddStandbyView(c.Request().Context(), middleware.Principal(c), scope(c).Tile.ID, node)
	return h.instance(c, "slices", "Adding a standby on "+node+". It shows streaming once the copy is done.", err, instance.SettingsView{})
}

// POST …/-/instances/:tile/standby-remove: remove the standby "id".
func (h *handler) RemoveStandby(c *echo.Context) error {
	err := h.orch.RemoveStandbyOf(c.Request().Context(), scope(c).Tile.ID, strings.TrimSpace(c.FormValue("id")))
	return h.instance(c, "slices", "Standby removed.", err, instance.SettingsView{})
}

// POST …/-/instances/:tile/standby-rebuild: copy the standby "id" again from
// the primary.
func (h *handler) RebuildStandby(c *echo.Context) error {
	v, err := h.orch.RebuildStandbyOf(c.Request().Context(), scope(c).Tile.ID, strings.TrimSpace(c.FormValue("id")))
	return h.instance(c, "slices", "Rebuilding the standby on "+v.Node+".", err, instance.SettingsView{})
}

// POST …/-/instances/:tile/failover: promote the standby on node "to".
// When the primary's node does not answer, "confirm" must be that node's name:
// the admin's word that it is gone.
func (h *handler) PromoteStandby(c *echo.Context) error {
	ctx := c.Request().Context()
	gone := false
	if fo, ok, err := h.orch.FailoverOptionsOf(ctx, scope(c).Tile.ID); err == nil && ok && fo.Unreachable {
		if strings.TrimSpace(c.FormValue("confirm")) != fo.Primary {
			return h.instance(c, "slices", "", errs.Conflictf("Type %s to confirm it is gone.", fo.Primary), instance.SettingsView{})
		}
		gone = true
	}
	_, err := h.orch.PromoteStandby(ctx, middleware.Principal(c), scope(c).Tile.ID, strings.TrimSpace(c.FormValue("to")), gone, strings.TrimSpace(c.FormValue("powered_off")), c.FormValue("allow_async") != "")
	note := "Promoting. The steps show under Last job; the old primary rejoins as a standby."
	if gone {
		note = "Promoting. The steps show under Last job; the old primary stays fenced until its node returns."
	}
	return h.instance(c, "slices", note, err, instance.SettingsView{})
}

// POST …/-/instances/:tile/memory: the tile's memory limit in MB, empty =
// none. The instance restarts under it.
func (h *handler) PGMemory(c *echo.Context) error {
	mb := 0
	if s := strings.TrimSpace(c.FormValue("memory_mb")); s != "" {
		var err error
		if mb, err = strconv.Atoi(s); err != nil || mb < 0 {
			return h.savedNote(c, "memory", "", errs.Invalidf("memory", "Memory is a number of MB."), instance.SettingsView{})
		}
	}
	_, _, err := h.orch.UpdateTile(c.Request().Context(), scope(c).Tile.ID, func(t *service.Tile) error {
		t.MemLimitMB = mb
		return nil
	})
	if inv, ok := errs.IsInvalid(err); ok && inv.Field == "limits.memory_mb" {
		err = errs.Invalidf("memory", "%s", inv.Msg)
	}
	return h.savedNote(c, "memory", "Saved. The instance restarts under the new limit.", err, instance.SettingsView{})
}

// POST …/-/instances/:tile/extensions: image (a custom image only), preload
// and extensions (one name per line); a field not posted stays as it is.
// A refusal of one of the three shows under it (422), what was typed kept.
func (h *handler) PGExt(c *echo.Context) error {
	form, err := c.FormValues()
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	in := service.PGExtIn{}
	typed := &instance.ExtView{}
	if form.Has("image") {
		img := strings.TrimSpace(form.Get("image"))
		in.Image, typed.Image = &img, img
	}
	if form.Has("preload") {
		l := nonBlank(strings.Split(form.Get("preload"), "\n"))
		in.Preload, typed.Preload = &l, form.Get("preload")
	}
	if form.Has("extensions") {
		l := nonBlank(strings.Split(form.Get("extensions"), "\n"))
		in.Extensions, typed.Extensions = &l, form.Get("extensions")
	}
	_, j, err := h.orch.SetPGExtensions(c.Request().Context(), middleware.Principal(c), scope(c).Tile.ID, in)
	if err != nil {
		by, rest := extFieldErrors(err)
		return h.instance(c, "settings", "", rest, instance.SettingsView{Ext: typed, Errors: by, Open: "extensions"})
	}
	note := "Saved. Applies on the next deploy."
	if j != nil {
		note = "Applying. Progress shows under Last job."
	}
	return h.instance(c, "settings", note, nil, instance.SettingsView{Open: "extensions"})
}

// POST …/-/instances/:tile/extensions/plan: Check. Queues the plan job for the
// extensions as typed; the plan lands in the drawer's plan region when the
// job ends (the stream sends it). A refusal shows over the row (422).
func (h *handler) PGExtPlan(c *echo.Context) error {
	form, err := c.FormValues()
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	in := service.PGExtIn{}
	if form.Has("extensions") {
		l := nonBlank(strings.Split(form.Get("extensions"), "\n"))
		in.Extensions = &l
	}
	// the box keeps what was typed; the other two fields stay as stored
	typed := &instance.ExtView{Extensions: form.Get("extensions")}
	if p, err := h.orch.PGExtensions(c.Request().Context(), scope(c).Tile.ID); err == nil || p.Plan != "" {
		typed.Image, typed.Preload = p.Image, strings.Join(p.Preload, "\n")
	}
	if _, err := h.orch.PlanPGExtensions(c.Request().Context(), middleware.Principal(c), scope(c).Tile.ID, in); err != nil {
		return h.instance(c, "settings", "", err, instance.SettingsView{Ext: typed, Open: "extensions"})
	}
	return h.instance(c, "settings", "", nil, instance.SettingsView{Ext: typed, Open: "extensions"})
}

// POST …/-/instances/:tile/extensions/apply: plan (its id) and confirm (the
// restart tick). A stale plan is refused with its message and a new plan is
// on its way (422); a plan that restarts without the tick is refused, not
// replanned.
func (h *handler) PGExtApply(c *echo.Context) error {
	opts := service.ApproveOpts{Confirm: c.FormValue("confirm") == "true"}
	_, j, err := h.orch.ApplyPGExtPlan(c.Request().Context(), middleware.Principal(c), scope(c).Tile.ID, strings.TrimSpace(c.FormValue("plan")), opts)
	if err != nil {
		return h.instance(c, "settings", "", err, instance.SettingsView{Open: "extensions"})
	}
	note := "Applied."
	if j != nil {
		note = "Applying. Progress shows under Last job."
	}
	return h.instance(c, "settings", note, nil, instance.SettingsView{Open: "extensions"})
}

// planView is the instance's last recipe plan as the row draws it; nil = no
// plan yet. A failed read is the view's Unread.
func (h *handler) planView(ctx context.Context, id string) *instance.ExtPlanView {
	p, err := h.orch.LastPGExtPlanOf(ctx, id)
	if err != nil {
		return &instance.ExtPlanView{Unread: unreadReason(err)}
	}
	if p == nil {
		return nil
	}
	v := &instance.ExtPlanView{
		ID: p.ID, Lines: p.Lines, PGUpdate: p.PGUpdate, Slices: p.Slices,
		Blockers: p.Blockers, Build: p.Build, Restart: p.Restart,
	}
	for _, ch := range p.Versions {
		switch {
		case ch.From == "":
			v.Versions = append(v.Versions, ch.Name+" "+ch.To+" added")
		case ch.To == "":
			v.Versions = append(v.Versions, ch.Name+" "+ch.From+" removed")
		default:
			v.Versions = append(v.Versions, ch.Name+" "+ch.From+" to "+ch.To)
		}
	}
	return v
}

// extUpdateLines are the daily check's findings as the row lists them.
func extUpdateLines(u *service.PGExtUpdates) []string {
	if u == nil {
		return nil
	}
	var out []string
	for _, c := range u.Changes {
		out = append(out, c.Package+" "+c.From+" to "+c.To)
	}
	return out
}

// extFieldErrors splits a refusal: the reasons that belong under the image,
// preload and extensions fields (the service names the image "image_ref"),
// and what is left for the banner when none does.
func extFieldErrors(err error) (map[string]string, error) {
	by := map[string]string{}
	for _, bad := range errs.Invalids(err) {
		f := cmp.Or(map[string]string{"image_ref": "image"}[bad.Field], bad.Field)
		if _, dup := by[f]; !dup && (f == "image" || f == "preload" || f == "extensions") {
			by[f] = bad.Msg
		}
	}
	if len(by) == 0 {
		return nil, err
	}
	return by, nil
}

// extForm is the Extensions row over the instance's state; a failed read
// leaves the row saying so, never the whole tab failing.
func (h *handler) extForm(ctx context.Context, id string, typed *instance.ExtView) *instance.ExtView {
	p, err := h.orch.PGExtensions(ctx, id)
	// Plan is set once the stored rows are read; a later failure is the live
	// read of the running server, which the form does not need
	if err != nil && p.Plan == "" {
		return &instance.ExtView{Unread: unreadReason(err)}
	}
	v := &instance.ExtView{
		Image: p.Image, Official: p.Official, Running: p.Running, Built: p.Built, Recipes: p.Recipes,
		Preload: strings.Join(p.Preload, "\n"), Extensions: strings.Join(p.Extensions, "\n"),
		Plan: p.Plan, Slices: p.Slices, Busy: p.Busy,
		Check: h.planView(ctx, id), Updates: extUpdateLines(p.Updates),
	}
	if typed != nil { // a refused save: what was typed
		v.Preload, v.Extensions = typed.Preload, typed.Extensions
		if !p.Official {
			v.Image = typed.Image
		}
	}
	return v
}

// extsOf fills o's extensions region: the names the instance lists or loads
// at start. o.Unread may be shared (the overview memo), so a failed read
// writes into a copy.
func (h *handler) extsOf(ctx context.Context, id string, o instance.OverviewView) instance.OverviewView {
	p, err := h.orch.PGExtensions(ctx, id)
	if err != nil {
		o.Unread = maps.Clone(o.Unread)
		if o.Unread == nil {
			o.Unread = map[string]string{}
		}
		o.Unread["extensions"] = unreadReason(err)
		return o
	}
	o.Extensions = nil
	for _, it := range p.Items {
		if it.Listed || it.Startup {
			o.Extensions = append(o.Extensions, instance.ExtRow{Name: it.Name, Installed: it.Installed, Startup: it.Startup, UsedBy: it.UsedBy})
		}
	}
	return o
}

// pgView is the service's settings as the Settings tab lists them, over
// what a refused save typed.
func pgView(p service.PGSettings, typed *instance.PGView) *instance.PGView {
	v := &instance.PGView{Restart: p.Restart, Risk: p.Risk, MemoryMB: p.MemoryMB}
	if typed != nil {
		v.AddName, v.AddValue = typed.AddName, typed.AddValue
	}
	for _, s := range p.Settings {
		r := instance.PGRow{Name: s.Name, Value: s.Value, Source: s.Source, Pending: s.Pending}
		if s.Source == service.PGSourceYours {
			r.Mine = s.Value
		}
		switch s.Group {
		case service.PGGroupMain:
			v.Main = append(v.Main, r)
		case service.PGGroupAdvanced:
			v.Advanced = append(v.Advanced, r)
		default:
			v.Other = append(v.Other, r)
		}
	}
	return v
}

// settingsView is the instance's allow list and env pairs over what a
// refused save typed.
func settingsView(c *echo.Context, m service.OperatedInstance, form instance.SettingsView) instance.SettingsView {
	s := scope(c)
	form.Allow = m.Allow
	form.CanAllow = can(c, s, "operated.allow")
	form.Open = cmp.Or(form.Open, c.FormValue("open"))
	if form.Add == "" {
		form.Add = s.Org.Slug + ":"
	}
	for _, k := range slices.Sorted(maps.Keys(m.EnvPairs)) {
		form.Pairs = append(form.Pairs, instance.Pair{
			From: k,
			To:   m.EnvPairs[k],
		})
	}
	for _, e := range s.Envs {
		form.Envs = append(form.Envs, e.Slug)
	}
	return form
}

// can asks the one gate about another verb on the scope's org.
func can(c *echo.Context, s service.Scope, v authz.Verb) bool {
	p := middleware.Principal(c)
	return p != nil && authz.Can(p.Access, v, authz.Resource{OrgID: s.Org.ID}) == nil
}

// drawerURL is an env canvas with node's drawer open on tab: a link from
// one drawer to another, in this env or any other of the org.
func drawerURL(org, stack, env, node, tab string) string {
	return "/" + org + "/" + stack + "/" + env + "?drawer=" + node + "&tab=" + tab
}

// logPane streams a tile's first container through the tile drawer's
// log route; false = no container yet.
func (h *handler) logPane(c *echo.Context, slug string, st service.TileStatus) (comp.LogPaneView, bool) {
	pane := comp.LogPaneView{Level: c.QueryParam("level"), Search: c.QueryParam("q")}
	if len(st.Replicas) == 0 {
		return pane, false
	}
	pane.StreamURL = render.EnvURL(c) + "/-/tiles/" + slug + "/logs/stream?container=" + st.Replicas[0].ID
	return pane, true
}

// instanceVolumes are the volumes an instance mounts or owns, once each.
func (h *handler) instanceVolumes(c *echo.Context, tileID, instanceID string) ([]service.Volume, error) {
	ctx := c.Request().Context()
	vols, err := h.orch.TileVolumes(ctx, tileID)
	if err != nil {
		return nil, err
	}
	all, err := h.orch.Volumes(ctx, service.VolumeScope{Kind: "env", ID: scope(c).Env.ID})
	if err != nil {
		return nil, err
	}
	for _, v := range all {
		owned := v.InstanceID != nil && *v.InstanceID == instanceID && !service.IsArchiveVolume(v)
		seen := slices.ContainsFunc(vols, func(w service.Volume) bool {
			return w.ID == v.ID
		})
		if owned && !seen {
			vols = append(vols, v)
		}
	}
	return vols, nil
}

// ---- slice tile ----

// GET …/-/slices/:tile
func (h *handler) Slice(c *echo.Context) error {
	if ok, err := render.ToShell(c, scope(c).Tile.ID); ok {
		return err
	}
	return h.slice(c, "", nil)
}

// POST …/-/slices/:tile/default-access
func (h *handler) SliceDefaultAccess(c *echo.Context) error {
	_, err := h.orch.SetSliceDefaultAccess(c.Request().Context(), scope(c).Tile.ID, c.FormValue("access"))
	return h.slice(c, "Saved.", err)
}

// POST …/-/slices/:tile/access: consumer (a tile slug of this env) and
// access.
func (h *handler) SliceAccess(c *echo.Context) error {
	ctx := c.Request().Context()
	s := scope(c)
	ts, err := h.orch.Tiles(ctx, s.Env.ID)
	if err != nil {
		return middleware.HTTPError(err)
	}
	i := slices.IndexFunc(ts, func(t service.Tile) bool {
		return t.Slug == c.FormValue("consumer")
	})
	if i < 0 {
		return echo.NewHTTPError(http.StatusBadRequest, "no such consumer in this env")
	}
	_, err = h.orch.SetSliceAccess(ctx, ts[i].ID, s.Tile.Slug, c.FormValue("access"))
	return h.slice(c, "Saved.", err)
}

// POST …/-/slices/:tile/url
func (h *handler) SliceURL(c *echo.Context) error {
	_, err := h.orch.SetSliceURL(c.Request().Context(), scope(c).Tile.ID, c.FormValue("url"))
	return h.slice(c, "Saved.", err)
}

// POST …/-/slices/:tile/on-remove
func (h *handler) SliceOnRemove(c *echo.Context) error {
	_, err := h.orch.SetSliceOnRemove(c.Request().Context(), scope(c).Tile.ID, c.FormValue("on_remove"))
	return h.slice(c, "Saved.", err)
}

// POST …/-/slices/:tile/bucket: version_days, quota_gb (a number or empty)
// and cors (origins, comma separated).
func (h *handler) SliceBucket(c *echo.Context) error {
	in := service.BucketSettings{CORSOrigins: []string{}}
	for _, f := range []struct {
		name string
		to   **int
	}{{"version_days", &in.VersionDays}, {"quota_gb", &in.QuotaGB}} {
		s := strings.TrimSpace(c.FormValue(f.name))
		if s == "" {
			continue
		}
		n, err := strconv.Atoi(s)
		if err != nil {
			return h.slice(c, "", errs.Invalidf(f.name, "%s is a whole number", f.name))
		}
		*f.to = &n
	}
	for _, o := range strings.Split(c.FormValue("cors"), ",") {
		if o = strings.TrimSpace(o); o != "" {
			in.CORSOrigins = append(in.CORSOrigins, o)
		}
	}
	_, err := h.orch.SetSliceBucket(c.Request().Context(), scope(c).Tile.ID, in)
	return h.slice(c, "Saved.", err)
}

// POST …/-/slices/:tile/restore: at (UTC), and one key or a prefix.
func (h *handler) SliceRestore(c *echo.Context) error {
	at, perr := time.Parse(time.RFC3339, atUTC(c.FormValue("at")))
	if perr != nil {
		return h.slice(c, "", errs.Invalidf("at", "pick the time to restore to"))
	}
	key, prefix := strings.TrimSpace(c.FormValue("key")), strings.TrimSpace(c.FormValue("prefix"))
	if key != "" {
		prefix = key
	}
	_, err := h.orch.RestoreSlice(c.Request().Context(), scope(c).Tile.ID, prefix, key != "", at)
	return h.slice(c, "Restore is running; the newest job shows where it is.", err)
}

// GET …/-/slices/:tile/usage: the Overview's lazy size facts.
func (h *handler) SliceUsage(c *echo.Context) error {
	u, err := h.orch.SliceUsage(c.Request().Context(), scope(c).Tile.ID)
	if err != nil {
		return respond.HTML(c, http.StatusOK, slice.Usage(0, 0, "Could not read the size: "+err.Error()))
	}
	return respond.HTML(c, http.StatusOK, slice.Usage(u.CurrentBytes, u.OldBytes, ""))
}

// POST …/-/slices/:tile/extensions: the ticked names (extension, repeated),
// the whole list; none ticked empties it. A refusal shows in the row (422).
func (h *handler) SliceExtensions(c *echo.Context) error {
	form, err := c.FormValues()
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	_, j, err := h.orch.SetSliceExtensions(c.Request().Context(), scope(c).Tile.ID, nonBlank(form["extension"]))
	note := "Saved. Applies on the next deploy."
	if j != nil {
		note = "Saved. The slice deploys now."
	}
	return h.slice(c, note, err)
}

// sliceExtView is a slice's extensions as the drawer shows them; a failed
// read says so in the region instead of failing the drawer. Only the names
// the slice lists, or that a listed one pulled in, are drawn.
func sliceExtView(ev service.SliceExtView, err error) *slice.ExtView {
	if err != nil {
		return &slice.ExtView{Unread: unreadReason(err)}
	}
	out := &slice.ExtView{Allowed: ev.Allowed, Listed: ev.Extensions}
	for _, it := range ev.Items {
		if it.Listed || it.AddedWith != "" {
			out.Items = append(out.Items, slice.ExtItem{Name: it.Name, Installed: it.Installed, Available: it.Available, AddedWith: it.AddedWith})
		}
	}
	return out
}

// POST …/-/slices/:tile/branch: env, instance, expires and at, each optional.
func (h *handler) SliceBranch(c *echo.Context) error {
	br, _, err := h.orch.BranchSlice(c.Request().Context(), middleware.Principal(c), scope(c).Tile.ID, service.BranchIn{
		Env:      strings.TrimSpace(c.FormValue("env")),
		Instance: strings.TrimSpace(c.FormValue("instance")),
		Expires:  strings.TrimSpace(c.FormValue("expires")),
		At:       atUTC(c.FormValue("at")),
	})
	return h.slice(c, "Branch "+br.Slug+" is filling in.", err)
}

// POST …/-/slices/:tile/delete
func (h *handler) SliceDelete(c *echo.Context) error {
	if _, err := h.orch.DeleteTile(c.Request().Context(), scope(c).Tile.ID); err != nil {
		return h.slice(c, "", err)
	}
	return deleting(c)
}

// deleting sends a drawer whose tile is queued for removal back to its
// env's canvas, as a tile's own delete does: the drawer would read a tile
// that is about to be gone.
func deleting(c *echo.Context) error {
	hamrmw.SetFlash(c, "Deleting "+scope(c).Tile.Name+".", hamrmw.FlashInfo)
	c.Response().Header().Set("HX-Redirect", render.EnvURL(c))
	return c.NoContent(http.StatusOK)
}

// sliceWord is a slice drawer's header word: a slice has no container, so it
// is whether it is provisioned, or what an imported engine is still doing.
func sliceWord(sv service.SliceView) string {
	if !sv.Provisioned && sv.Waiting == "" {
		return "idle"
	}
	return cmp.Or(sv.Waiting, "provisioned")
}

// sliceKey is what an imported engine's slice drawer shows that can change:
// the header word, and where the slice and each of its logins stand.
func sliceKey(sv service.SliceView, w service.SliceWords) string {
	h := fnv.New64a()
	_, _ = fmt.Fprintf(h, "%q %q %q %q", sliceWord(sv), w.State, w.Reason, w.Logins) // map keys print sorted
	return strconv.FormatUint(h.Sum64(), 36)
}

// slice is the slice tile drawer: SliceOf and Bindings. A GET opens ?tab=;
// a save answers Settings with its row open, a refusal in that row.
func (h *handler) slice(c *echo.Context, note string, actErr error) error {
	status, msg := http.StatusOK, ""
	tab := c.QueryParam("tab")
	if c.Request().Method == http.MethodPost {
		tab = "settings"
	}
	if actErr != nil {
		var ok bool
		if msg, ok = render.Refuse(c, c.FormValue("open"), actErr); !ok {
			return middleware.HTTPError(actErr)
		}
		status, note = http.StatusUnprocessableEntity, ""
	}
	ctx := c.Request().Context()
	s := scope(c)
	t := s.Tile
	sv, err := h.orch.SliceOf(ctx, t.ID)
	if err != nil {
		return middleware.HTTPError(err)
	}
	bs, err := h.orch.Bindings(ctx, t.ID)
	if err != nil {
		return middleware.HTTPError(err)
	}
	js, err := h.orch.TileJobs(ctx, []string{t.ID}, 1)
	if err != nil {
		return middleware.HTTPError(err)
	}
	words, err := h.orch.SliceWords(ctx, t.ID)
	if err != nil {
		return middleware.HTTPError(err)
	}
	word := sliceWord(sv)
	eng := sv.Info
	v := slice.View{
		Node:          t.ID,
		Name:          t.Name,
		Base:          render.EnvURL(c) + "/-/slices/" + t.Slug,
		Tab:           slice.Tab(tab),
		Open:          c.FormValue("open"),
		Status:        word,
		Location:      s.Stack.Name + " / " + s.Env.Name,
		EnvColor:      s.Env.Color,
		ReadOnly:      !can(c, s, "tile.write"),
		CanBranch:     sv.Provisioned && eng.Branch,
		Error:         msg,
		ProvisionFrom: sv.ProvisionFrom,
		Blocker:       sv.Blocker,
		DefaultAccess: sv.DefaultAccess,
		FileOwned:     s.Stack.ConfigRepo != "",
		OnRemove:      sv.OnRemove,
		HasPooler:     eng.Pooler,
		URL:           sv.URL,
		Provisioned:   sv.Provisioned,
		DBName:        sv.Name,
		Note:          note,
		Bucket:        eng.Buckets,
		VersionDays:   sv.VersionDays,
		QuotaGB:       sv.QuotaGB,
		CORS:          strings.Join(sv.CORSOrigins, ", "),
		Noun:          words.Noun,
		SliceNote:     eng.Note,
		State:         words.State,
		Reason:        words.Reason,
		Confirm:       words.Confirm,
	}
	if len(js) > 0 {
		j := render.JobView(render.EnvURL(c), js[0])
		v.Job, v.JobWhen = &j, js[0].CreatedAt
	}
	if eng.Label != "" { // an imported engine: the stream draws the badge again when it moves
		shown := words
		if v.Tab != slice.Tabs[0] { // only Overview draws them; a redraw elsewhere closes the open row
			shown = service.SliceWords{}
		}
		v.Thing, v.Live = eng.Noun, v.Base+"/live?tab="+v.Tab+"&was="+sliceKey(sv, shown)
	}
	if eng.Extensions {
		ev, err := h.orch.SliceExtensions(ctx, t.ID)
		v.Ext = sliceExtView(ev, err)
		if v.Tab == slice.Tabs[0] { // only Overview has the live region
			v.Live = v.Base + "/live"
		}
	}
	// Target is <stack>:<env>:<tile>; a slug never holds a colon.
	if at := strings.Split(sv.Target, ":"); len(at) == 3 {
		v.Target = strings.Join(at, "/")
		v.TargetLink = drawerURL(s.Org.Slug, at[0], at[1], sv.TargetTileID, instance.Tabs[0])
	}
	for _, b := range bs {
		v.Consumers = append(v.Consumers, slice.Consumer{
			Slug:   b.Consumer,
			Name:   b.Name,
			Link:   render.EnvURL(c) + "?drawer=" + b.ConsumerID + "&tab=settings&open=dbaccess",
			Kind:   b.Kind,
			Access: b.Access,
			User:   b.User,
			Since:  b.Since,
			State:  words.Logins[b.ConsumerID].State,
			Reason: words.Logins[b.ConsumerID].Reason,
		})
	}
	body := slice.Overview(v)
	if v.Tab == "settings" {
		body = slice.Settings(v)
	}
	return respond.HTML(c, status, slice.Drawer(v, body))
}

// ---- proxy ----

// GET …/-/logs: the log viewer over the kept lines (tile.read); with
// ?before= only the next page of lines. Absent while log history is off.
func (h *handler) Logs(c *echo.Context) error {
	if !h.orch.LogsOn() {
		return echo.ErrNotFound
	}
	if ok, err := h.logsToShell(c); ok {
		return err
	}
	v, err := render.LogHistory(c, h.orch, scope(c))
	if err != nil {
		return middleware.HTTPError(err)
	}
	if c.QueryParam("before") != "" {
		return respond.HTML(c, http.StatusOK, comp.LogHistoryMore(v))
	}
	return respond.HTML(c, http.StatusOK, comp.LogHistory(v))
}

// logsToShell sends a plain load of the log viewer to the drawer it sits
// in: the tile's Logs tab for one tile's (?from=tile), else the env's.
func (h *handler) logsToShell(c *echo.Context) (bool, error) {
	s := scope(c)
	node := "env:" + s.Env.ID
	if c.QueryParam("from") == "tile" {
		ts, err := h.orch.Tiles(c.Request().Context(), s.Env.ID)
		if err != nil {
			return true, middleware.HTTPError(err)
		}
		for _, t := range ts {
			if t.Slug == c.QueryParam("tile") {
				node = t.ID
			}
		}
	}
	return render.ToShellTab(c, node, "logs", "")
}

// GET …/-/dns-banner: the hosts that still resolve away from their ingress
// node (tile.read); empty once DNS matches.
func (h *handler) DNSBanner(c *echo.Context) error {
	m, err := h.orch.EnvDNSBanner(c.Request().Context(), scope(c).Env.ID)
	if err != nil {
		return middleware.HTTPError(err)
	}
	return respond.HTML(c, http.StatusOK, envui.DNSBanner(dnsBannerView(render.EnvURL(c)+"/-/dns-banner", m)))
}

func dnsBannerView(url string, m service.DNSMove) envui.DNSBannerView {
	rows := func(hs []service.DNSHost, hand bool) (out []envui.DNSRow) {
		for _, h := range hs {
			r := envui.DNSRow{Host: h.Host, Points: "nothing"}
			if len(h.Points) > 0 {
				r.Points = strings.Join(h.Points, ", ")
			}
			if hand {
				var recs []string
				for _, rec := range h.Records {
					recs = append(recs, rec.Type+" "+rec.Value)
				}
				r.Records = strings.Join(recs, ", ")
			}
			out = append(out, r)
		}
		return out
	}
	return envui.DNSBannerView{URL: url, Hand: rows(m.Hand, true), Held: rows(m.Managed, false)}
}

// GET …/-/proxy
func (h *handler) Proxy(c *echo.Context) error {
	if ok, err := render.ToShell(c, "proxy"); ok {
		return err
	}
	rs, err := h.orch.Routes(c.Request().Context(), scope(c).Env.ID)
	if err != nil {
		return middleware.HTTPError(err)
	}
	return respond.HTML(c, http.StatusOK, proxy.Routes(h.proxyView(c, rs)))
}

// POST …/-/proxy/recheck (tile, host): probe one route's certificate now.
func (h *handler) ProxyRecheck(c *echo.Context) error {
	ctx := c.Request().Context()
	rs, err := h.orch.Routes(ctx, scope(c).Env.ID)
	if err != nil {
		return middleware.HTTPError(err)
	}
	if !slices.ContainsFunc(rs, func(r service.Route) bool { return r.TileID == c.FormValue("tile") && r.Host == c.FormValue("host") }) {
		return middleware.HTTPError(errs.ErrNotFound)
	}
	if _, err := h.orch.RecheckCert(ctx, c.FormValue("tile"), c.FormValue("host")); err != nil {
		return middleware.HTTPError(err)
	}
	return respond.HTML(c, http.StatusOK, proxy.Routes(h.proxyView(c, rs)))
}

func (h *handler) proxyView(c *echo.Context, rs []service.Route) proxy.View {
	ids := make([]string, len(rs))
	for i, r := range rs {
		ids[i] = r.ID
	}
	gates := h.orch.DomainGates(c.Request().Context(), scope(c).Env.ID, ids)
	v := proxy.View{Live: render.EnvURL(c) + "/-/proxy"}
	for _, r := range rs {
		cs, ok := h.orch.CertState(r.Host)
		rc := ""
		if can(c, scope(c), "domain.write") {
			rc = render.EnvURL(c) + "/-/proxy/recheck?tile=" + url.QueryEscape(r.TileID) + "&host=" + url.QueryEscape(r.Host)
		}
		v.Rows = append(v.Rows, proxy.Route{
			Cert:  render.Cert(cs, ok, rc),
			Gate:  gates[r.ID].User,
			Lock:  gates[r.ID].Locked,
			Host:  r.Host,
			Path:  r.Path,
			Tile:  r.Tile,
			Port:  fmt.Sprint(r.ContainerPort),
			HTTPS: r.HTTPS,
			Auto:  r.Auto,
			Raw:   r.RawCaddy != "",
		})
	}
	return v
}

// GET …/-/internet
func (h *handler) Internet(c *echo.Context) error {
	if ok, err := render.ToShell(c, "internet"); ok {
		return err
	}
	sc := scope(c)
	rows, err := h.orch.Outbound(c.Request().Context(), sc.Env.ID)
	if err != nil {
		return middleware.HTTPError(err)
	}
	v := outbound.View{Live: c.Request().URL.Path}
	for _, r := range rows {
		v.Rows = append(v.Rows, outbound.Row{Name: r.Name, LastSeen: r.LastSeen, Bytes: r.Bytes, Live: r.Live})
	}
	return respond.HTML(c, http.StatusOK, outbound.Drawer(v))
}

// ---- volume ----

// GET …/-/volumes/:volume?tab=
func (h *handler) Volume(c *echo.Context) error {
	if ok, err := render.ToShell(c, c.Param("volume")); ok {
		return err
	}
	return h.volume(c, c.QueryParam("tab"), "", nil)
}

// MountVolume is the Overview's Mount form: the tile, the path, read-only or not.
func (h *handler) MountVolume(c *echo.Context) error {
	_, j, err := h.orch.MountVolume(c.Request().Context(), c.Param("volume"), c.FormValue("tile"), c.FormValue("path"), c.FormValue("mode") == "ro")
	note := "Mounted."
	if j != nil {
		note = "Mounted, redeploying."
	}
	return h.volume(c, "overview", note, err)
}

func (h *handler) BackupNow(c *echo.Context) error {
	_, err := h.orch.BackupNow(c.Request().Context(), c.Param("volume"), c.FormValue("dest"), c.FormValue("method"), c.FormValue("mode"))
	return h.volume(c, "backups", "backup queued", err)
}

func (h *handler) Restore(c *echo.Context) error {
	id := c.Param("volume")
	_, err := h.orch.RestoreBackup(c.Request().Context(), middleware.Principal(c), c.QueryParam("run"), id, id)
	return h.volume(c, "backups", "restore queued", err)
}

// AddSchedule takes the add form: method, dest, repeat, at, tz, keep, mode. An
// empty field takes its default (local disk, 03:00, UTC, keep 7, pause).
func (h *handler) AddSchedule(c *echo.Context) error {
	cron, err := volume.CronOf(c.FormValue("repeat"), c.FormValue("at"))
	if err != nil {
		return h.volume(c, "backups", "", errs.Invalidf("repeat", "%s", err))
	}
	keep := 7
	if k := strings.TrimSpace(c.FormValue("keep")); k != "" {
		if keep, err = strconv.Atoi(k); err != nil {
			return h.volume(c, "backups", "", errs.Invalidf("keep", "keep is a number"))
		}
	}
	s := service.ScheduleSpec{
		Method:   c.FormValue("method"),
		Cron:     cron,
		Timezone: c.FormValue("tz"),
		Keep:     keep,
		Mode:     c.FormValue("mode"),
	}
	if d := c.FormValue("dest"); d != "" {
		s.DestID = &d
	}
	_, err = h.orch.AddBackupSchedule(c.Request().Context(), c.Param("volume"), s)
	return h.volume(c, "backups", "schedule added", err)
}

// SaveSchedule is a schedule's Apply: its keep and mode, the rest as it was.
func (h *handler) SaveSchedule(c *echo.Context) error {
	ctx := c.Request().Context()
	ss, err := h.orch.BackupSchedules(ctx, c.Param("volume"))
	if err != nil {
		return middleware.HTTPError(err)
	}
	i := slices.IndexFunc(ss, func(s service.BackupSchedule) bool { return s.ID == c.Param("schedule") })
	if i < 0 {
		return echo.NewHTTPError(http.StatusNotFound, "no such schedule")
	}
	b := ss[i]
	spec := service.ScheduleSpec{Method: b.Method, DestID: b.DestID, Cron: b.Cron, Timezone: b.Timezone, Keep: b.Keep, Mode: b.Mode}
	if v := strings.TrimSpace(c.FormValue("keep")); v != "" && b.Method != "base" {
		if spec.Keep, err = strconv.Atoi(v); err != nil {
			return h.volume(c, "backups", "", errs.Invalidf("keep", "keep is a number"))
		}
	}
	if v := c.FormValue("mode"); v != "" {
		spec.Mode = v
	}
	_, err = h.orch.UpdateBackupSchedule(ctx, b.ID, spec)
	return h.volume(c, "backups", "schedule saved", err)
}

// DeleteSchedule only deletes a schedule of this volume.
func (h *handler) DeleteSchedule(c *echo.Context) error {
	ctx := c.Request().Context()
	ss, err := h.orch.BackupSchedules(ctx, c.Param("volume"))
	if err != nil {
		return middleware.HTTPError(err)
	}
	if !slices.ContainsFunc(ss, func(s service.BackupSchedule) bool { return s.ID == c.Param("schedule") }) {
		return echo.NewHTTPError(http.StatusNotFound, "no such schedule")
	}
	return h.volume(c, "backups", "schedule deleted", h.orch.DeleteBackupSchedule(ctx, c.Param("schedule")))
}

// volume is the volume drawer on tab.
func (h *handler) volume(c *echo.Context, tab, note string, actErr error) error {
	msg, status, fail := refused(actErr)
	if fail != nil {
		return fail
	}
	ctx, s := c.Request().Context(), scope(c)
	vol, err := h.orch.Volume(ctx, c.Param("volume"))
	if err != nil {
		return middleware.HTTPError(err)
	}
	b, err := h.backups(c, vol)
	if err != nil {
		return middleware.HTTPError(err)
	}
	v := volume.View{
		Node:     vol.ID,
		Name:     vol.Slug,
		Scope:    vol.ScopeKind,
		Base:     b.Base,
		Tab:      volume.Tab(tab),
		Status:   "idle",
		Location: s.Stack.Name + " / " + s.Env.Name,
		EnvColor: s.Env.Color,
		Error:    msg,
	}
	if msg == "" {
		v.Note = note
	}
	if b.Live {
		v.Status = "running"
	}
	b.Poll = polls(c, note, msg)
	var body templ.Component
	switch v.Tab {
	case "backups":
		body = volume.Backups(b)
	case "settings":
		ms, err := h.mounts(c, vol.Slug)
		if err != nil {
			return middleware.HTTPError(err)
		}
		enforced, err := h.orch.CapEnforced(ctx, vol)
		if err != nil {
			return middleware.HTTPError(err)
		}
		d, err := h.volumeData(c, vol, b.Base)
		if err != nil {
			return middleware.HTTPError(err)
		}
		why := blocked(vol, ms)
		if why == "" && vol.ScopeKind == "env" && vol.OrphanedAt == nil && s.Stack.ConfigRepo != "" {
			why = "Remove it from the stack file."
		}
		body = volume.Settings(v, why, h.capCard(c, vol, h.storage(c, vol.ID), enforced), d)
	default:
		o := volume.OverviewView{
			Docker:  vol.Name,
			Created: vol.CreatedAt,
			OldCopy: service.OldCopy(vol),
		}
		if o.OldCopy {
			if goes, err := h.orch.OrphanGoesOn(ctx, vol); err == nil && !goes.IsZero() {
				o.OldGoes = goes.Format("02-01") // released: its day
			}
		}
		if o.Removal, err = h.removal(c, vol, b.Base); err != nil {
			return middleware.HTTPError(err)
		}
		if vol.OrphanedAt == nil && !service.IsArchiveVolume(vol) {
			o.Backup = &volume.BackupFact{Words: "No backup", None: true, Setup: b.Base + "?tab=backups", Node: vol.ID}
			if n := len(b.Schedules); n > 0 {
				o.Backup = &volume.BackupFact{Words: volume.Runs(b.Schedules[0].Cron)}
				if n > 1 {
					o.Backup.Words += " and " + strconv.Itoa(n-1) + " more"
				}
			}
		}
		o.Mounts, err = h.mounts(c, vol.Slug)
		if err != nil {
			return middleware.HTTPError(err)
		}
		if o.Mount, err = h.mountForm(c, vol, b.Base); err != nil {
			return middleware.HTTPError(err)
		}
		o.Storage = h.storage(c, vol.ID)
		enforced, err := h.orch.CapEnforced(ctx, vol)
		if err != nil {
			return middleware.HTTPError(err)
		}
		o.Cap = h.capFact(c, vol, o.Storage, enforced)
		if err := h.diskScreens(c, vol, &o); err != nil {
			return middleware.HTTPError(err)
		}
		if err := h.dataJob(c, vol.ID, &o); err != nil {
			return middleware.HTTPError(err)
		}
		body = volume.Overview(o)
	}
	return respond.HTML(c, status, volume.Drawer(v, body))
}

// storage is where the volume lives, from the disk's cache (a read never
// runs a helper). nil when it cannot be told: the drawer then says nothing.
// The node's name and link are a node admin's (members never get the node).
func (h *handler) storage(c *echo.Context, volumeID string) *volume.Storage {
	st, err := h.orch.VolumeStorage(c.Request().Context(), volumeID)
	if err != nil {
		return nil
	}
	s := &volume.Storage{Disk: st.OnDisk, Docker: st.InDocker, State: st.State, Folder: st.Folder, SizeBytes: st.SizeBytes}
	if st.Ghost == "bound" { // the object's folder is the one to show: it is the wrong one
		s.Mismatch, s.Folder = true, st.Device
	}
	if !st.SizeAt.IsZero() {
		s.SizeAt = render.Ago(st.SizeAt)
	}
	if st.SizeBytes >= 0 {
		s.Size = render.Size(st.SizeBytes)
	}
	if p := middleware.Principal(c); p != nil && authz.Can(p.Access, "node.manage", authz.Resource{}) == nil {
		s.Node, s.NodeOpen = st.Node, "/-/admin/nodes?drawer=node:"+st.NodeID
	} else {
		s.Folder = "" // a path on the host is the admin's too
	}
	return s
}

// mountForm is the Mount button: for a writer, on a live env volume that no
// instance owns and a stack file does not declare, with a tile to mount on.
func (h *handler) mountForm(c *echo.Context, vol service.Volume, base string) (*volume.MountForm, error) {
	if vol.ScopeKind != "env" || vol.OrphanedAt != nil || vol.InstanceID != nil || scope(c).Stack.ConfigRepo != "" || !can(c, scope(c), "tile.write") {
		return nil, nil
	}
	ts, err := h.orch.Tiles(c.Request().Context(), scope(c).Env.ID)
	if err != nil {
		return nil, err
	}
	f := &volume.MountForm{Action: base + "/mount"}
	for _, t := range ts {
		if slices.Contains([]string{"service", "image", "cron", "function"}, t.Kind) {
			f.Tiles = append(f.Tiles, volume.MountTile{ID: t.ID, Name: t.Name})
		}
	}
	if len(f.Tiles) == 0 {
		return nil, nil
	}
	return f, nil
}

// polls is how many times History re-reads after an action queued a
// job: five (10 s) on the action's answer, then what ?poll= counts down.
func polls(c *echo.Context, note, msg string) int {
	if note != "" && msg == "" {
		return 5
	}
	n, _ := strconv.Atoi(c.QueryParam("poll")) // absent or bad = no polling
	return min(max(n, 0), 5)
}

// blocked is why a volume cannot be deleted now; "" = it can.
func blocked(vol service.Volume, ms []volume.Mount) string {
	if vol.InstanceID != nil {
		return "Its operated instance owns it. It goes when the instance does."
	}
	if len(ms) > 0 {
		return "Detach before deleting: " + ms[0].Tile + " mounts it. The mount lives in that tile's settings."
	}
	return ""
}

// mounts are the env tiles whose volume lines ("slug:/path") name slug.
// ponytail: mirrors the service's unexported mounter check; a verb when a
// second caller needs it.
func (h *handler) mounts(c *echo.Context, slug string) ([]volume.Mount, error) {
	ts, err := h.orch.Tiles(c.Request().Context(), scope(c).Env.ID)
	if err != nil {
		return nil, err
	}
	var out []volume.Mount
	for _, t := range ts {
		for _, l := range strings.Split(t.Volumes, "\n") {
			if sl, path, ok := service.MountedVolume(l); ok && sl == slug {
				out = append(out, volume.Mount{Tile: t.Name, Path: path})
			}
		}
	}
	return out, nil
}

// keepOf is a schedule's keep as the panel shows it; a base backup has none,
// its recovery window keeps it.
func keepOf(s service.BackupSchedule) string {
	if s.Method == "base" {
		return ""
	}
	return fmt.Sprint(s.Keep)
}

// pitr is the instance's point-in-time recovery health for its Backups tab.
func (h *handler) pitr(c *echo.Context, tileID string) (instance.PITRView, error) {
	s, err := h.orch.PITRStatus(c.Request().Context(), tileID)
	if err != nil {
		return instance.PITRView{}, err
	}
	v := instance.PITRView{
		On: s.On, Days: s.Days, Dest: s.Dest, Local: s.Local, Bundles: s.Bundles,
		Size: render.Size(s.Bytes), Waiting: s.Waiting, Error: s.Error,
		Edit: can(c, scope(c), "tile.write"),
	}
	if src, at, ok := h.orch.RestoreCandidate(c.Request().Context(), tileID); ok {
		v.Of, v.At = src.Name, at
	}
	if s.From != nil {
		v.From = *s.From
	}
	if s.To != nil {
		v.To = *s.To
	}
	for _, r := range s.Ranges {
		v.Ranges = append(v.Ranges, instance.PITRRange{From: r.From, To: r.To})
	}
	if b := s.LastBase; b != nil {
		v.Base = &instance.PITRBase{At: b.At, OK: b.OK, Active: b.Active, Error: b.Error}
	}
	return v, nil
}

// backups is one volume's schedules, runs, and what a backup can go to
// and with.
func (h *handler) backups(c *echo.Context, vol service.Volume) (volume.BackupsView, error) {
	ctx := c.Request().Context()
	b := volume.BackupsView{
		ID:    vol.ID,
		Name:  vol.Slug,
		Base:  render.EnvURL(c) + "/-/volumes/" + vol.ID,
		Dests: []volume.Option{{Value: "", Label: "local disk"}},
	}
	if p := middleware.Principal(c); p != nil {
		b.Edit = authz.Can(p.Access, "backup.write", authz.Resource{OrgID: scope(c).Org.ID}) == nil
	}
	scheds, err := h.orch.BackupSchedules(ctx, vol.ID)
	if err != nil {
		return b, err
	}
	runs, err := h.orch.BackupRuns(ctx, vol.ID)
	if err != nil {
		return b, err
	}
	dests, err := h.orch.BackupDests(ctx, scope(c).Org.ID)
	if err != nil {
		return b, err
	}
	b.Methods, err = h.orch.BackupMethods(ctx, vol.ID)
	if err != nil {
		return b, err
	}
	b.Stops, err = h.orch.BackupStops(ctx, vol.ID)
	if err != nil {
		return b, err
	}
	names := map[string]string{"": "local disk"}
	for _, d := range dests {
		if d.Kind == "local" { // the "" option above already is the local disk
			names[d.ID] = names[""]
			continue
		}
		names[d.ID] = d.Name
		b.Dests = append(b.Dests, volume.Option{Value: d.ID, Label: d.Name})
	}
	for _, s := range scheds {
		dest := ""
		if s.DestID != nil {
			dest = *s.DestID
		}
		b.Schedules = append(b.Schedules, volume.Schedule{
			ID:     s.ID,
			Method: s.Method,
			Cron:   s.Cron,
			TZ:     s.Timezone,
			Mode:   s.Mode,
			Dest:   names[dest],
			Keep:   keepOf(s),
		})
	}
	for _, r := range runs {
		b.Runs = append(b.Runs, volume.Run{
			ID:         r.ID,
			Status:     r.Status,
			Trigger:    r.Trigger,
			When:       r.CreatedAt,
			Size:       render.Size(r.SizeBytes),
			Error:      r.Error,
			Dest:       cmp.Or(names[r.DestID], r.Dest),
			Restorable: r.Status == "done" && r.ObjectKey != "" && !service.IsBaseKey(r.ObjectKey),
		})
		if r.Status == "queued" || r.Status == "running" {
			b.Live = true
		}
	}
	return b, nil
}
