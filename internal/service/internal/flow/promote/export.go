package promote

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/robfig/cron/v3"
	"go.yaml.in/yaml/v3"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/deploy"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/params"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/settings"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/planfile"
	"github.com/FyrmForge/stackr/internal/service/internal/slug"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// omap is a mapping that keeps the order keys were put in, so the file reads
// top down (version, stack, params ...) and a zero value is simply never put.
type omap []kv

type kv struct {
	k string
	v any
}

func (m *omap) put(k string, v any) { *m = append(*m, kv{k, v}) }

func (m omap) MarshalYAML() (any, error) {
	n := &yaml.Node{Kind: yaml.MappingNode}
	for _, e := range m {
		var k, v yaml.Node
		if err := k.Encode(e.k); err != nil {
			return nil, err
		}
		if err := v.Encode(e.v); err != nil {
			return nil, err
		}
		n.Content = append(n.Content, &k, &v)
	}
	return n, nil
}

// Export writes a stack live as a stackr-compose.yml: every env of the
// ladder (envID ""), or just the one env, with the tiles, volumes, params and
// domains as the file keys that make them, defaults left out. A promote env
// carries from: promote. A secret is its name only, a ref stays a ref.
// Planning the result against each exported env reads clean. Read-only.
//
// ponytail: the file has one params: block for the whole stack, so a param
// that differs between envs (or is missing in some) keeps its name and loses
// its value, with a warning. One backup schedule per volume is carried (several are warned); literal domain hosts that came
// from a params ref, a literal basic-auth password and a literal protect
// password are not carried. A promote env exported alone has no rung below it
// in the file, so its from: is left out.
func (f *Flow) Export(ctx context.Context, stackID, envID string) ([]byte, []string, error) {
	var warns []string
	d := f.D
	st, err := d.Stacks.Get(ctx, stackID)
	if err != nil {
		return nil, nil, err
	}
	ladder, err := d.Envs.Ladder(ctx, st.ID)
	if err != nil {
		return nil, nil, err
	}
	var envs []store.Environment
	for i, e := range ladder {
		if envID != "" && e.ID != envID {
			continue
		}
		if e.FromKind == environment.FromPromote && (i == 0 || envID != "") {
			warns = append(warns, "environment "+e.Slug+": promotes from a rung the file does not hold; from: left out")
		}
		envs = append(envs, e)
	}
	if len(envs) == 0 {
		if envID != "" {
			if e, err := d.Envs.Get(ctx, envID); err == nil && e.Type == environment.Ephemeral {
				return nil, nil, errs.Conflictf("%s is a PR env; a PR env is not on the ladder, so it is not exported.", e.Slug)
			}
		}
		return nil, nil, errs.Conflictf("This stack has no environment to export.")
	}
	if st.ConfigRepo != "" {
		warns = append(warns, "pr_envs: not carried; add it to the file by hand if the stack uses PR envs")
	}
	res, err := f.Resources.ListAll(ctx)
	if err != nil {
		return nil, nil, err
	}
	var out omap
	out.put("version", 1)
	out.put("stack", st.Slug)
	if live, err := f.placementsOf(ctx, ladder[0].ID); err != nil {
		return nil, nil, err
	} else if live != nil {
		putPlacing(&out, live.Stack)
	}

	ps, err := f.exportParams(ctx, st, envs, envID == "")
	if err != nil {
		return nil, nil, err
	}
	if len(ps) > 0 {
		out.put("params", ps)
	}
	if m := defaultsMap(st.Settings); len(m) > 0 {
		out.put("defaults", m)
	}
	var doms []any
	for _, r := range res {
		if r.StackID == nil || *r.StackID != st.ID {
			continue
		}
		x := omap{{"host", r.Host}}
		if r.ACMEEmail != "" {
			x.put("acme_email", r.ACMEEmail)
		}
		if r.IncludeEnvOnDefault {
			x.put("include_env_on_default", true)
		}
		doms = append(doms, x)
	}
	if len(doms) > 0 {
		out.put("domains", doms)
	}

	em := omap{}
	for _, e := range envs {
		body, err := f.exportEnv(ctx, st, e, ladder[0].ID == e.ID || envID != "", res, &warns)
		if err != nil {
			return nil, nil, err
		}
		em.put(e.Slug, body)
	}
	out.put("environments", em)

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(out); err != nil {
		return nil, nil, err
	}
	return buf.Bytes(), warns, enc.Close()
}

// exportParams is the file's params: block: per group, one block per env
// holding that env's own values (a secret by name and type only), the pr
// block from the stack's PR scope, envs with the same block sharing a key.
func (f *Flow) exportParams(ctx context.Context, st store.Stack, envs []store.Environment, withPR bool) (map[string]planfile.Group, error) {
	blocks := map[string]map[string]planfile.Entry{}
	read := func(env string, sc params.Scope) error {
		vals, err := f.D.Params.Values(ctx, sc, true)
		if err != nil || len(vals) == 0 {
			return err
		}
		blocks[env] = map[string]planfile.Entry{}
		for key, v := range vals {
			e := planfile.Entry{Secret: v.Secret}
			if !v.Secret {
				e.Value = v.V
			}
			blocks[env][key] = e
		}
		return nil
	}
	var order []string
	for _, e := range envs {
		order = append(order, e.Slug)
		if err := read(e.Slug, params.Scope{Kind: "env", ID: e.ID}); err != nil {
			return nil, err
		}
	}
	if withPR {
		if err := read(planfile.PR, params.Scope{Kind: "stack_pr", ID: st.ID}); err != nil {
			return nil, err
		}
	}
	return planfile.Collapse(blocks, append(order, planfile.PR)), nil
}

// exportEnv is one environment section: its from/branch, knobs, tiles and
// volumes. alone is true when the env has no rung below it in the file.
func (f *Flow) exportEnv(ctx context.Context, st store.Stack, e store.Environment, alone bool, res []store.DomainResource, warns *[]string) (omap, error) {
	d := f.D
	env := omap{}
	switch {
	case e.FromKind == environment.FromBranch:
		env.put("branch", e.FromBranch)
		if !e.Auto {
			env.put("auto", false)
		}
	case e.FromKind == environment.FromPromote && !alone:
		env.put("from", environment.FromPromote)
		if e.Auto {
			env.put("auto", true)
		}
	}
	if e.Color != "" {
		env.put("color", e.Color)
	}
	if live, err := f.placementsOf(ctx, e.ID); err != nil {
		return nil, err
	} else if live != nil {
		pl := live.Env
		if pl.Pin == live.Inherit { // it sits where the stack or org puts it: say nothing
			pl.Pin = ""
		}
		putPlacing(&env, pl)
	}
	if _, in, err := f.D.Tiers.Of(ctx, st.OrgID, e.Slug); err != nil {
		return nil, err
	} else if !in {
		env.put("locked", e.Locked)
	}
	if m := defaultsMap(e.Settings); len(m) > 0 {
		env.put("defaults", m)
	}
	live, err := d.Tiles.List(ctx, e.ID)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(live, func(a, b store.Tile) int { return cmp.Compare(a.Slug, b.Slug) })
	tiles := omap{}
	for _, t := range live {
		body, err := f.exportTile(ctx, st, t, res, warns)
		if err != nil {
			return nil, err
		}
		tiles.put(t.Slug, body)
	}
	if len(tiles) > 0 {
		env.put("tiles", tiles)
	}
	vols, err := d.Volumes.List(ctx, volume.Scope{Kind: "env", ID: e.ID})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(vols, func(a, b store.Volume) int { return cmp.Compare(a.Slug, b.Slug) })
	vm := omap{}
	for _, v := range vols {
		if v.InstanceID != nil || v.OrphanedAt != nil {
			continue
		}
		body := omap{}
		if v.MaxSizeMB != nil {
			body.put("max_size_mb", *v.MaxSizeMB)
		}
		// one schedule is written back; none or several are left out, so a
		// re-apply never removes a schedule the file did not ask about
		if f.VolumeBackup != nil {
			cr, keep, n, err := f.VolumeBackup(ctx, v.ID)
			if err != nil {
				return nil, err
			}
			if _, perr := cron.ParseStandard(cr); n == 1 && perr == nil {
				body.put("backup", omap{{"schedule", cr}, {"keep", keep}})
			} else if n > 1 {
				*warns = append(*warns, "volume "+v.Slug+" has several backup schedules; backup: is left out")
			}
		}
		vm.put(v.Slug, body)
	}
	if len(vm) > 0 {
		env.put("volumes", vm)
	}
	return env, nil
}

// defaultsMap is a settings blob as the defaults: keys that are set.
// A literal basic-auth pair is a secret and is left out (the plan reads an
// omitted pair as untouched).
func defaultsMap(blob string) map[string]any {
	s, err := settings.Parse(blob)
	if err != nil {
		return nil
	}
	b, _ := json.Marshal(Defaults(s))
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	if pw, ok := m["protect_password"].(string); ok && !planfile.IsRef(pw) {
		delete(m, "protect_user")
		delete(m, "protect_password")
	}
	return m
}

func splitLines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

func jsonStrings(blob string) map[string]string {
	var m map[string]string
	if strings.TrimSpace(blob) != "" {
		_ = json.Unmarshal([]byte(blob), &m)
	}
	return m
}

var secretName = regexp.MustCompile(`(?i)pass|secret|token|key|credential|private|auth|dsn`)

// refSecrets swaps the literal value of each secret-looking name for a
// params ref (collection = the tile, name = the key in lower case): the file
// goes in git. The param is the admin's to create, so each one is warned.
func refSecrets(m map[string]string, tile, what string, warns *[]string) map[string]string {
	for _, k := range slices.Sorted(maps.Keys(m)) {
		v := m[k]
		if v == "" || strings.Contains(v, "${{") || !secretName.MatchString(k) {
			continue
		}
		ref := "${{ params." + slug.Suggest(tile) + "." + slug.Suggest(strings.ToLower(k)) + " }}"
		m[k] = ref
		*warns = append(*warns, fmt.Sprintf("tile %s %s %s: looks like a secret; written as %s, create that param", tile, what, k, ref))
	}
	return m
}

// exportTile is toRow backwards: every key the row sets that the file would
// not default to.
func (f *Flow) exportTile(ctx context.Context, st store.Stack, t store.Tile, res []store.DomainResource, warns *[]string) (omap, error) {
	b := omap{}
	str := func(k, v string) {
		if v != "" {
			b.put(k, v)
		}
	}
	num := func(k string, v int) {
		if v != 0 {
			b.put(k, v)
		}
	}
	list := func(k, v string) {
		if l := splitLines(v); len(l) > 0 {
			b.put(k, l)
		}
	}
	if t.Kind != tile.Service && t.Kind != tile.Image && t.Kind != tile.Operated {
		b.put("type", t.Kind)
	}
	pgOperated := false
	if t.Kind == tile.Operated {
		m, err := f.D.Operated.GetByTile(ctx, t.ID)
		if err != nil && !errors.Is(err, errs.ErrNotFound) {
			return nil, err
		}
		str("engine", m.Engine)
		if len(m.Allow) > 0 {
			b.put("allow", []string(m.Allow))
		}
		if len(m.EnvPairs) > 0 {
			b.put("env_pairs", map[string]string(m.EnvPairs))
		}
		if instanceInfo(m).PITR {
			b.put("pitr_days", m.PITRDays) // 0 too: the file says off, not "leave it"
		}
		if len(m.Settings) > 0 {
			b.put("settings", map[string]string(m.Settings))
		}
		if len(m.Preload) > 0 && !deploy.RecipeBuilt(m.ExtBuild) { // a built instance's startup modules come from its recipes
			b.put("preload", slices.Clone([]string(m.Preload)))
		}
		if len(m.Extensions) > 0 {
			b.put("extensions", slices.Clone([]string(m.Extensions)))
		}
		if m.PreferSync {
			b.put("sync", true)
			if m.SyncRequired {
				b.put("sync_required", true)
			}
			if m.SyncLimitMS > 0 && m.SyncLimitMS != 10 {
				b.put("sync_limit_ms", m.SyncLimitMS)
			}
		}
		info := instanceInfo(m)
		if f.StandbyNames != nil && info.Replicas {
			if ns, err := f.StandbyNames(ctx, t); err == nil && len(ns) > 0 {
				ents := make([]any, 0, len(ns))
				for _, s := range ns {
					if s.Sync == "" || s.Sync == "auto" {
						ents = append(ents, s.Node)
					} else {
						ents = append(ents, omap{{"node", s.Node}, {"sync", s.Sync}})
					}
				}
				b.put("standbys", ents)
			}
		}
		if pgOperated = info.Versioned; pgOperated {
			// the major, not the exact tag: a minor moves with `operated update`, and a file
			// that pins it would roll it back
			if t.ImageRef != "" && !deploy.RecipeBuilt(m.ExtBuild) && imageRepo(t.ImageRef) != imageRepo(deploy.InstanceImage(m)) {
				str("image", t.ImageRef) // a custom build (postgis) is not recreated from a major
			} else if major := cmp.Or(m.Major, deploy.ImageMajor(t.ImageRef)); major > 0 {
				b.put("major", major)
			}
		}
	}
	if !pgOperated {
		str("image", t.ImageRef)
	}
	if tile.Builds(t) {
		if t.GitURL != st.ConfigRepo {
			str("git_url", t.GitURL)
		}
		if t.GitBranch != cmp.Or(st.ConfigBranch, "main") {
			str("branch", t.GitBranch)
		}
		bd := omap{}
		if t.BuildContext != "" && t.BuildContext != "." {
			bd.put("context", t.BuildContext)
		}
		if t.DockerfilePath != "" && t.DockerfilePath != "Dockerfile" {
			bd.put("dockerfile", t.DockerfilePath)
		}
		if len(bd) > 0 {
			b.put("build", bd)
		}
		if m := refSecrets(jsonStrings(t.BuildArgs), t.Name, "build_args", warns); len(m) > 0 {
			b.put("build_args", m)
		}
		list("watch_paths", t.WatchPaths)
	}
	if t.UpdatePolicy == "auto" {
		b.put("update_policy", "auto")
	}
	str("tag_policy", t.TagPolicy)
	str("entrypoint", t.Entrypoint)
	str("command", t.Command)
	num("port", t.ContainerPort)
	list("published_ports", t.PublishedPorts)
	list("published_allow", t.PublishedAllow)
	str("endpoint_protocol", t.EndpointProtocol)
	if h := exportHealth(t); len(h) > 0 {
		b.put("health", h)
	}
	if t.CPULimit != 0 || t.MemLimitMB != 0 {
		l := omap{}
		if t.CPULimit != 0 {
			l.put("cpu", t.CPULimit)
		}
		if t.MemLimitMB != 0 {
			l.put("memory_mb", t.MemLimitMB)
		}
		b.put("limits", l)
	}
	str("user", t.User)
	num("shm_size_mb", t.ShmSizeMB)
	if t.Privileged {
		b.put("privileged", true)
	}
	list("devices", t.Devices)
	list("lan", t.Lan)
	str("internet", t.Internet)
	str("build_internet", t.BuildInternet)
	if t.HostNetwork {
		b.put("network", "host")
	}
	if t.RestartPolicy != "" && t.RestartPolicy != "always" && t.RestartPolicy != "unless-stopped" {
		b.put("restart", t.RestartPolicy)
	}
	list("depends_on", t.DependsOn)
	list("files", t.Files)
	list("volumes", t.Volumes)
	if t.Replicas > 1 {
		b.put("replicas", t.Replicas)
	}
	if m := refSecrets(jsonStrings(t.EnvJSON), t.Name, "env", warns); len(m) > 0 {
		b.put("env", m)
	}
	str("schedule", t.Schedule)
	if t.Trigger != "" && t.Trigger != tile.Manual {
		b.put("trigger", t.Trigger)
	}
	if t.TimeoutMinutes != tile.DefaultTimeout {
		num("timeout_minutes", t.TimeoutMinutes)
	}
	if t.Kind == tile.Slice {
		str("provision_from", deref(t.ProvisionFrom))
		if a := deref(t.DefaultAccess); a != tile.Write {
			str("default_access", a)
		}
		if o := deref(t.OnRemove); o != tile.Keep {
			str("on_remove", o)
		}
		if u := tile.URLOf(t); u != tile.Direct {
			str("url", u)
		}
		if t.VersionDays != nil {
			b.put("version_days", *t.VersionDays) // 0 too: off, where nil is the default 7
		}
		if t.QuotaGB != nil {
			num("quota_gb", *t.QuotaGB)
		}
		if len(t.CORSOrigins) > 0 {
			b.put("cors_origins", slices.Clone([]string(t.CORSOrigins)))
		}
		if len(t.Extensions) > 0 {
			b.put("extensions", slices.Clone([]string(t.Extensions)))
		}
	}
	if len(t.SliceAccess) > 0 {
		var sa []any
		for _, a := range t.SliceAccess {
			sa = append(sa, omap{{"from", a.From}, {"access", a.Access}})
		}
		b.put("slice_access", sa)
	}
	if t.Kind == tile.Operated || t.Kind == tile.Slice {
		return b, nil
	}
	have, err := f.D.Domains.ListByTile(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(have, func(a, c store.Domain) int { return cmp.Compare(a.Position, c.Position) })
	var ds []any
	for _, row := range have {
		if x, w, ok := exportDomain(row, t, res); ok {
			ds = append(ds, x)
			if w != "" {
				*warns = append(*warns, fmt.Sprintf("domain %s: %s", row.Host, w))
			}
		}
	}
	if len(ds) > 0 {
		b.put("domains", ds)
	}
	return b, nil
}

// exportDomain is one claim; false for a generated redirect (no file row)
// and a literal basic-auth password is left out with a warning (it would be a
// value in git); planning the file then shows a basic_auth change.
func exportDomain(row store.Domain, t store.Tile, res []store.DomainResource) (omap, string, bool) {
	var warn string
	if row.Auto && row.RedirectTo != "" {
		return nil, "", false
	}
	x := omap{}
	switch {
	case row.Auto:
		x.put("auto", true)
	case row.ResourceID != nil:
		i := slices.IndexFunc(res, func(r store.DomainResource) bool { return r.ID == *row.ResourceID })
		if i < 0 {
			x.put("host", row.Host)
			break
		}
		x.put("apex", res[i].Host)
	default:
		x.put("host", row.Host)
	}
	if row.Path != "" {
		x.put("path", row.Path)
	}
	if row.ContainerPort != 0 && row.ContainerPort != t.ContainerPort {
		x.put("port", row.ContainerPort)
	}
	if !row.HTTPS {
		x.put("https", false)
	}
	if !row.ForceHTTPS {
		x.put("force_https", false)
	}
	if row.RedirectTo != "" {
		x.put("redirect_to", row.RedirectTo)
	}
	var ex domain.Extras
	if strings.TrimSpace(row.ProxyJSON) != "" {
		_ = json.Unmarshal([]byte(row.ProxyJSON), &ex)
	}
	p := omap{}
	if a := ex.BasicAuth; a != nil {
		if planfile.IsRef(a.Password) {
			p.put("basic_auth", omap{{"user", a.User}, {"password", a.Password}})
		} else {
			warn = "basic auth password is not a param ref; left out, planning this file removes the basic auth, add it by hand"
		}
	}
	if ex.Websockets {
		p.put("websockets", true)
	}
	if ex.MaxBodyMB != 0 {
		p.put("max_body_mb", ex.MaxBodyMB)
	}
	if ti := ex.Timeouts; ti != nil {
		to := omap{}
		for _, k := range []struct {
			n string
			v int
		}{{"dial", ti.Dial}, {"read", ti.Read}, {"write", ti.Write}} {
			if k.v != 0 {
				to.put(k.n, k.v)
			}
		}
		p.put("timeouts", to)
	}
	if len(ex.Headers) > 0 {
		p.put("headers", ex.Headers)
	}
	if len(ex.Methods) > 0 {
		p.put("methods", ex.Methods)
	}
	if ex.StripPrefix {
		p.put("strip_prefix", true)
	}
	if ex.SecHeaders {
		p.put("security_headers", true)
	}
	if ex.Through != "" {
		p.put("through", ex.Through)
	}
	if len(ex.Allow) > 0 {
		p.put("allow", ex.Allow)
	}
	if fa := ex.ForwardAuth; fa != nil {
		w := omap{{"url", fa.URL}}
		if len(fa.CopyHeaders) > 0 {
			w.put("copy_headers", fa.CopyHeaders)
		}
		p.put("forward_auth", w)
	}
	if len(p) > 0 {
		x.put("proxy", p)
	}
	if row.TileIngress != "" {
		x.put("tile_ingress", row.TileIngress)
	}
	if len(row.Records) > 0 {
		var rs []any
		for _, r := range row.Records {
			e := omap{}
			if r.Name != "" {
				e.put("name", r.Name)
			}
			e.put("type", r.Type)
			e.put("value", r.Value)
			rs = append(rs, e)
		}
		x.put("records", rs)
	}
	return x, warn, true
}

// imageRepo is an image reference without its tag or digest.
func imageRepo(ref string) string {
	ref, _, _ = strings.Cut(ref, "@")
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		ref = ref[:i]
	}
	return ref
}

// exportHealth is the health: block, empty parts left out.
func exportHealth(t store.Tile) omap {
	h := omap{}
	put := func(o *omap, k string, v int) {
		if v != 0 {
			o.put(k, v)
		}
	}
	if t.HealthHTTPPath != "" {
		x := omap{{"path", t.HealthHTTPPath}}
		if t.HealthHTTPStatus != 0 {
			x.put("status", HealthStatus(t.HealthHTTPStatus))
		}
		put(&x, "interval", t.HealthHTTPIntervalS)
		put(&x, "timeout", t.HealthHTTPTimeoutS)
		put(&x, "retries", t.HealthHTTPRetries)
		h.put("http", x)
	}
	if t.HealthExecCmd != "" {
		x := omap{{"cmd", t.HealthExecCmd}}
		put(&x, "interval", t.HealthExecIntervalS)
		put(&x, "timeout", t.HealthExecTimeoutS)
		put(&x, "retries", t.HealthExecRetries)
		put(&x, "start_period", t.HealthExecStartPeriodS)
		h.put("exec", x)
	}
	return h
}

func instanceInfo(m store.OperatedInstance) deploy.EngineInfo {
	i, _ := deploy.DescribeInstance(m)
	return i
}
