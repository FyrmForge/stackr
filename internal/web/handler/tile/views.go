package tile

import (
	"bytes"
	"cmp"
	"encoding/json"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	comp "github.com/FyrmForge/stackr/internal/ui/components"
	ui "github.com/FyrmForge/stackr/internal/ui/drawer/tile"
	"github.com/FyrmForge/stackr/internal/web/render"
)

// when is a moment the drawer shows, zero for none.
func when(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}

// runKind: a cron or function keeps no container up; its runs are its life.
func runKind(kind string) bool {
	return kind == "cron" || kind == "function"
}

// pulls mirrors the tile leaf's Pulls: the artifact is a registry image the
// row names, so the watcher has something to say about it.
func pulls(t service.Tile) bool {
	return t.Kind == "image" || (runKind(t.Kind) && t.GitURL == "")
}

// source is the header subtitle (v0 appSubtitle): the image a tile runs,
// or the repo it builds.
func source(t service.Tile) string {
	if t.GitURL == "" {
		return t.ImageRef
	}
	s := strings.TrimPrefix(t.GitURL, "https://")
	return strings.TrimPrefix(s, "git@")
}

func replicas(s service.TileStatus) []ui.ReplicaView {
	out := make([]ui.ReplicaView, 0, len(s.Replicas))
	for _, r := range s.Replicas {
		out = append(out, ui.ReplicaView{
			ID:     r.ID,
			Name:   r.Name,
			State:  r.State,
			Health: r.Health,
			Tag:    s.Generation[r.ID],
		})
	}
	return out
}

func statusView(env string, t service.Tile, s service.TileStatus, ds []service.Domain) ui.StatusView {
	v := ui.StatusView{
		Word:      s.Word,
		Replicas:  replicas(s),
		PausedFor: s.PausedFor,
		URLs:      domainRows(ds),
		Ports:     strings.Fields(t.PublishedPorts),
	}
	if s.PausedSince != nil {
		v.PausedSince = *s.PausedSince
	}
	if t.ContainerPort != 0 {
		v.Port = strconv.Itoa(t.ContainerPort)
	}
	if s.LastJob != nil {
		j := render.JobView(env, *s.LastJob)
		v.Job = &j
		v.JobWhen = s.LastJob.CreatedAt
	}
	return v
}

// logsView follows a replica, or a run: the one asked for, else a run
// kind's latest.
func logsView(c *echo.Context, base string, t service.Tile, s service.TileStatus, lastRun string) ui.LogsView {
	v := ui.LogsView{
		Replicas:  replicas(s),
		Container: c.QueryParam("container"),
		Run:       c.QueryParam("run"),
		Runs:      runKind(t.Kind),
	}
	if v.Runs && v.Run == "" {
		v.Run = lastRun
	}
	if !v.Runs && v.Container == "" && len(v.Replicas) > 0 {
		v.Container = v.Replicas[0].ID
	}
	url := base + "/logs/stream?container=" + v.Container
	if v.Run != "" {
		url = base + "/logs/stream?run=" + v.Run
	}
	v.Pane = comp.LogPaneView{StreamURL: url, Level: c.QueryParam("level"), Search: c.QueryParam("q")}
	return v
}

// terminalView shells into a replica: the one asked for, else the first.
func terminalView(c *echo.Context, s service.TileStatus) ui.TerminalView {
	sc := middleware.ScopeOf(c)
	v := ui.TerminalView{Replicas: replicas(s), Container: c.QueryParam("container")}
	if v.Container == "" && len(v.Replicas) > 0 {
		v.Container = v.Replicas[0].ID
	}
	v.URL = "/api/v1/orgs/" + sc.Org.Slug + "/stacks/" + sc.Stack.Slug + "/envs/" + sc.Env.Slug +
		"/tiles/" + sc.Tile.Slug + "/terminal?container=" + url.QueryEscape(v.Container)
	return v
}

func domainRows(ds []service.Domain) []ui.DomainRow {
	var out []ui.DomainRow
	for _, d := range ds {
		out = append(out, ui.DomainRow{
			ID:       d.ID,
			Host:     d.Host,
			Path:     d.Path,
			Port:     strconv.Itoa(d.ContainerPort),
			HTTPS:    d.HTTPS,
			Auto:     d.Auto,
			Redirect: d.RedirectTo,
			Raw:      d.RawCaddy,
		})
	}
	return out
}

// accessView is a domain's stored access as the drawer reads it; the caller
// adds the editor's URL.
func accessView(a service.DomainAccess) *ui.DomainAccessView {
	v := &ui.DomainAccessView{Through: a.Through, Mode: "anyone", Addresses: a.Allow, Default: a.Default, Problem: a.Problem}
	if a.Allow != nil {
		v.Mode = "only"
	}
	return v
}

// portsView is the tile's stored port sources as the drawer reads them: the
// word anyone, an empty value and no list are all Anyone.
func portsView(t service.Tile, problem string) *ui.DomainAccessView {
	v := &ui.DomainAccessView{Mode: "anyone", Problem: problem}
	var l []string
	for e := range strings.SplitSeq(t.PublishedAllow, "\n") {
		if e = strings.TrimSpace(e); e != "" {
			l = append(l, e)
		}
	}
	if len(l) > 0 && (len(l) != 1 || l[0] != "anyone") {
		v.Mode, v.Addresses = "only", l
	}
	return v
}

// drawPorts puts the editor's staged form over the stored sources, open.
func (st *accessStage) drawPorts(v *ui.DomainAccessView) {
	if st == nil || v == nil {
		return
	}
	v.Mode, v.Addresses, v.Error, v.Open = st.mode, st.addrs, st.err, true
}

// draw puts the editor's staged form over its row and opens it.
func (st *accessStage) draw(rows []ui.DomainRow) {
	if st == nil {
		return
	}
	for i := range rows {
		if rows[i].ID != st.id || rows[i].Access == nil {
			continue
		}
		a := rows[i].Access
		a.Through, a.Mode, a.Addresses, a.Error, a.Open = st.through, st.mode, st.addrs, st.err, true
	}
}

func ingressView(t service.TileIngressView) *ui.TileIngressView {
	v := &ui.TileIngressView{Picked: t.Picked, Label: t.Label, Why: t.Why, Private: t.Private, Blocked: t.Blocked}
	for _, ch := range t.Choices {
		v.Choices = append(v.Choices, ui.IngressChoice{Name: ch.Name, Label: ch.Label, Hint: ch.Hint, Disabled: ch.Disabled})
	}
	return v
}

// draw opens the refused editor of its row with the reason.
func (st *ingressStage) draw(rows []ui.DomainRow) {
	if st == nil {
		return
	}
	for i := range rows {
		if rows[i].ID == st.id && rows[i].Ingress != nil {
			rows[i].Ingress.Error, rows[i].Ingress.Open, rows[i].Ingress.Ask = st.err, true, st.ask
			rows[i].Ingress.Picked, rows[i].Ingress.Refused = st.picked, true
		}
	}
}

// envView is the tile's env as rows and as the editor's lines.
func envView(blob string) ui.EnvView {
	m := envMap(blob)
	var v ui.EnvView
	var lines []string
	for _, k := range slices.Sorted(maps.Keys(m)) {
		val := m[k]
		ref := strings.Contains(val, "${{")
		v.Rows = append(v.Rows, ui.EnvRow{Name: k, Value: val, Ref: ref, Multi: strings.Contains(val, "\n")})
		if strings.Contains(val, "\n") {
			v.Kept = append(v.Kept, k)
			continue
		}
		lines = append(lines, k+"="+val)
	}
	v.Text = strings.Join(lines, "\n")
	return v
}

// rowLines is the KEY=VALUE text of the rows form: every stored variable
// with the value its var.NAME field posted, then the new_name, new_value
// pair. A value on more than one line has no field and stays as stored.
func rowLines(blob string, form url.Values) string {
	m := envMap(blob)
	var ls []string
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if strings.Contains(m[k], "\n") {
			continue
		}
		v := m[k]
		// only a row changed since the form was drawn (its orig. twin): a
		// stale drawer never writes back what someone else has since changed
		if form.Has("var."+k) && (!form.Has("orig."+k) || form.Get("var."+k) != form.Get("orig."+k)) {
			v = form.Get("var." + k)
		}
		ls = append(ls, k+"="+v)
	}
	if n, v := strings.TrimSpace(form.Get("new_name")), form.Get("new_value"); n != "" || v != "" {
		ls = append(ls, n+"="+v)
	}
	return strings.Join(ls, "\n")
}

// newDup refuses a new_name the tile already has: the pair would overwrite
// that variable without saying so.
func newDup(blob string, form url.Values) error {
	n := strings.TrimSpace(form.Get("new_name"))
	if _, ok := envMap(blob)[n]; ok && n != "" {
		return errs.Invalidf("new_name", "%s already exists. Edit its row instead.", n)
	}
	return nil
}

// envMap reads a tile's JSON map column; Validate keeps it a map of
// strings, so a bad blob reads as empty.
func envMap(blob string) map[string]string {
	m := map[string]string{}
	_ = json.Unmarshal([]byte(blob), &m)
	return m
}

func encode(m map[string]string) string {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	_ = e.Encode(m)
	return strings.TrimSpace(b.String())
}

// withLines is blob after the editor saved text (KEY=VALUE per line): the
// lines replace the map, except a value on more than one line, which no
// line could hold, stays. An unchanged map keeps the stored text, so an
// untouched save is no change at all. A line that is not KEY=VALUE is
// refused, and the blob of the good lines comes with the refusal, so the
// service can say what else is wrong in the same save.
func withLines(key, blob, text string) (string, error) {
	next := map[string]string{}
	var bad []string // every line that is not KEY=VALUE, at once
	for i, l := range strings.Split(text, "\n") {
		l = strings.TrimRight(l, "\r")
		if strings.TrimSpace(l) == "" || strings.HasPrefix(strings.TrimSpace(l), "#") {
			continue
		}
		k, val, ok := strings.Cut(l, "=")
		if !ok {
			bad = append(bad, strconv.Itoa(i+1))
			continue
		}
		next[strings.TrimSpace(k)] = val
	}
	var err error
	switch len(bad) {
	case 0:
	case 1:
		err = errs.Invalidf(key, "Line %s is not KEY=VALUE.", bad[0])
	default:
		err = errs.Invalidf(key, "Lines %s are not KEY=VALUE.", strings.Join(bad, ", "))
	}
	cur := envMap(blob)
	for k, val := range cur {
		if _, set := next[k]; !set && strings.Contains(val, "\n") {
			next[k] = val
		}
	}
	if maps.Equal(cur, next) {
		return blob, err
	}
	return encode(next), err
}

// without is blob with name dropped.
func without(blob, name string) string {
	m := envMap(blob)
	delete(m, name)
	return encode(m)
}

// jobsView is the rows; base is the tile's drawer URL, "" = the viewer
// may not cancel. The tab polls itself, quickly while a job is moving.
func jobsView(drawer, slug, base string, retry bool, js []service.Job) ui.JobsView {
	v := ui.JobsView{Poll: drawer + "?tab=jobs"}
	env, _, _ := strings.Cut(drawer, "/tiles/") // the env's /-/ prefix, where its job logs are
	for i, j := range js {
		r := ui.JobRow{
			Href:  env + "/jobs/" + j.ID,
			Kind:  j.Kind,
			Line:  j.Line,
			State: j.State,
			When:  j.CreatedAt,
			Error: j.Error,
			Waits: j.Waits,
			Here:  j.State == "failed" && j.Kind == "promote" && slug != "" && service.StoppedAt(j) == slug,
		}
		// Only the newest row: an older failure is not what the tile is stuck on.
		if i == 0 && j.State == "failed" && j.Kind == "promote" && retry {
			r.Retry = drawer + "/deploy" // the promote's own retry is a whole-env job; this tile's deploy is the way back
		}
		if j.FinishedAt == nil {
			v.Fast = true
			if base != "" {
				r.Cancel = base + "/jobs/" + j.ID + "/cancel"
			}
		}
		v.Rows = append(v.Rows, r)
	}
	return v
}

func imageView(t service.Tile, i service.ImageState) ui.ImageView {
	return ui.ImageView{
		Ref:        t.ImageRef,
		Digest:     i.Digest,
		LastDigest: i.LastDigest,
		LastTag:    i.LastTag,
		Checked:    when(i.CheckedAt),
		LastError:  i.LastError,
		Status:     i.Status,
		Version:    i.LastVersion,

		VersionUnread: i.VersionErr != "",
	}
}

func runsView(base string, s service.TileStatus, rs []service.Run) ui.RunsView {
	// always polled: a run that starts later appears, "next run" stays fresh
	v := ui.RunsView{Next: when(s.NextRun), Poll: base + "?tab=runs"}
	for _, r := range rs {
		row := ui.RunRow{
			ID:      r.ID,
			Status:  r.Status,
			Trigger: r.Trigger,
			Started: when(r.StartedAt),
			Live:    r.Status == "queued" || r.Status == "running",
		}
		if r.StartedAt != nil && r.FinishedAt != nil {
			row.Took = service.HumanDuration(r.FinishedAt.Sub(*r.StartedAt))
		}
		if r.ExitCode != nil {
			row.Exit = strconv.Itoa(*r.ExitCode)
		}
		if r.PeakMemBytes != nil {
			row.Mem = service.HumanBytes(*r.PeakMemBytes)
		}
		if r.CPUMs != nil {
			row.CPU = service.HumanDuration(time.Duration(*r.CPUMs) * time.Millisecond)
		}
		v.Rows = append(v.Rows, row)
		v.Fast = v.Fast || row.Live
	}
	return v
}

// volumeRows are the Storage row's volumes, each opening its drawer's
// Backups tab.
func volumeRows(env string, vs []service.Volume) []ui.VolumeRow {
	var out []ui.VolumeRow
	for _, x := range vs {
		state := "in use"
		switch {
		case x.OrphanedAt == nil:
		case service.OldCopy(x):
			state = "old copy from a move"
		default:
			state = "removed on " + x.OrphanedAt.Format("02-01")
		}
		out = append(out, ui.VolumeRow{
			ID:     x.ID,
			Name:   cmp.Or(x.Slug, x.Name), // the name its tile mounts, not the docker one
			State:  state,
			Drawer: env + "/-/volumes/" + x.ID + "?tab=backups",
		})
	}
	return out
}

// rung is one level above the tile: its name and stored settings.
type rung struct{ name, blob string }

// inherit fills what each limit the tile leaves empty inherits: the
// nearest rung (rungs nearest first) that sets it, and its value.
func inherit(sv *ui.SettingsView, rungs []rung) error {
	sv.From, sv.Inherit = map[string]string{}, map[string]string{}
	for _, r := range rungs {
		var b service.SettingsBlob
		if strings.TrimSpace(r.blob) != "" {
			if err := json.Unmarshal([]byte(r.blob), &b); err != nil {
				return err
			}
		}
		set := func(key, val string) {
			if _, done := sv.Inherit[key]; !done && sv.Vals[key] == "" {
				sv.From[key], sv.Inherit[key] = r.name, val
			}
		}
		if b.Internet != nil && *b.Internet != "" {
			set("internet", *b.Internet)
		}
		if b.CPULimit != nil {
			set("cpu_limit", strconv.FormatFloat(*b.CPULimit, 'f', -1, 64))
		}
		if b.MemLimitMB != nil {
			set("mem_limit_mb", strconv.Itoa(*b.MemLimitMB))
		}
	}
	return nil
}

// ingressWord is where traffic comes in: the tile's own pick, else the
// one in effect and the rung it comes from ("From env: h4." names env).
func ingressWord(name, own, from string) string {
	if own != "" {
		return own
	}
	k, _, _ := strings.Cut(strings.TrimSuffix(strings.TrimPrefix(from, "From "), "."), ":")
	if k == "" || k == "default" {
		return name
	}
	return name + " (from " + k + ")"
}
