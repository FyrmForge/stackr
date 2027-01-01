package main

import (
	"bufio"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

var (
	stackCols    = []string{"slug", "name", "description", "config_repo", "id"}
	envCols      = []string{"slug", "name", "type", "from_kind", "from_branch", "auto", "release_id", "id"}
	tileCols     = []string{"slug", "name", "kind", "image_ref", "git_url", "container_port", "id"}
	operatedCols = []string{"engine", "allow", "env_pairs", "tile_id", "id"}
	sliceCols    = []string{"slug", "kind", "provision_from", "default_access", "on_remove", "url", "id"}
	releaseCols  = []string{"number", "commit", "message", "source", "runs_in", "state", "created_at", "id"}
	domainCols   = []string{"host", "path", "container_port", "https", "force_https", "redirect_to", "move", "id"}
	paramCols    = []string{"collection", "name", "kind", "value", "scope_kind"}
	volumeCols   = []string{"slug", "name", "scope_kind", "orphaned_at", "id"}
	schedCols    = []string{"id", "method", "cron", "timezone", "keep", "mode", "dest_id"}
	runCols      = []string{"id", "status", "trigger", "dest", "created_at", "size_bytes", "object_key", "error"}
	pinCols      = []string{"slug", "repo", "branch", "commit_sha", "digest", "image_id"}
	tileRunCols  = []string{"id", "status", "trigger", "exit_code", "peak_mem_bytes", "cpu_ms", "reason", "created_at", "finished_at"}
)

// tileFlags are the tile settings a create or set takes: flag -> PATCH key.
// Only the flags given are sent (B1, B21, B22).
func tileFlags(c *cobra.Command) map[string]string {
	f := c.Flags()
	for _, s := range [][2]string{
		{"image", "image ref (image tiles)"},
		{"git", "git URL (service tiles)"},
		{"branch", "git branch"},
		{"dockerfile", "Dockerfile path"},
		{"context", "build context"},
		{"watch-paths", "paths whose change triggers a build, one per line"},
		{"env-json", "environment, a JSON object of strings: '{\"KEY\":\"value\"}'"},
		{"build-args", "build args, a JSON object of strings: '{\"ARG\":\"value\"}'"},
		{"volumes", "mounts, one per line: volume:/path[:ro], host:/host/path:/path[:ro] (needs admin approval) or share:name/sub:/path[:ro]"},
		{"command", "the command, split like a shell would (quotes work, nothing expands)"},
		{"entrypoint", "the entrypoint, split like a shell would (quotes work, nothing expands)"},
		{"published-ports", "ports published on the host, one per line: host:container[/udp]"},
		{"published-allow", "who may reach the published ports, one address, range, ${{ }} param ref or the word anyone per line (IPv4)"},
		{"protocol", "endpoint protocol"},
		{"health-http-path", "HTTP health check path"},
		{"health-http-status", "HTTP health check expected status: a code like 200 or a class like 2xx"},
		{"health-exec-cmd", "health check command, run in the container"},
		{"user", "run as user"},
		{"devices", "devices, one per line: host[:container[:perms]] (needs admin approval)"},
		{"lan", "LAN access, one ip|cidr[:port] per line (needs admin approval)"},
		{"internet", "internet access: open or none (empty inherits the cascade)"},
		{"build-internet", "internet during the image build: open or none (empty is open)"},
		{"restart", "restart policy"},
		{"depends-on", "tiles to start first, one per line: tile[:started|healthy|completed]"},
		{"files", "files from the repo to mount, one per line: repo/path:/container/path[:template]"},
		{"shared-net", "shared network"},
		{"update-policy", "update policy"},
		{"tag-policy", "tag policy"},
		{"schedule", "cron expression, CRON_TZ= prefix allowed (cron tiles)"},
		{"trigger", "manual or on_deploy (function tiles)"},
	} {
		f.String(s[0], "", s[1])
	}
	for _, s := range [][2]string{
		{"port", "container port"},
		{"health-http-interval", "HTTP health check interval, seconds"},
		{"health-http-timeout", "HTTP health check timeout, seconds"},
		{"health-http-retries", "HTTP health check retries"},
		{"health-exec-interval", "command health check interval, seconds"},
		{"health-exec-timeout", "command health check timeout, seconds"},
		{"health-exec-retries", "command health check retries"},
		{"health-exec-start-period", "command health check start period, seconds"},
		{"memory", "memory limit, MB"},
		{"shm-size", "shm size, MB"},
		{"replicas", "replica count"},
		{"timeout", "a run's timeout, minutes (cron and function tiles; 0 = 30)"},
	} {
		f.Int(s[0], 0, s[1])
	}
	f.Float64("cpus", 0, "CPU limit")
	f.Bool("privileged", false, "run privileged (needs admin approval)")
	f.Bool("host-network", false, "use the server's network (needs admin approval)")
	return map[string]string{
		"image":                    "image_ref",
		"git":                      "git_url",
		"branch":                   "git_branch",
		"dockerfile":               "dockerfile_path",
		"context":                  "build_context",
		"watch-paths":              "watch_paths",
		"env-json":                 "env_json",
		"build-args":               "build_args",
		"volumes":                  "volumes",
		"command":                  "command",
		"entrypoint":               "entrypoint",
		"published-ports":          "published_ports",
		"published-allow":          "published_allow",
		"protocol":                 "endpoint_protocol",
		"health-http-path":         "health_http_path",
		"health-http-status":       "health_http_status",
		"health-exec-cmd":          "health_exec_cmd",
		"user":                     "user",
		"devices":                  "devices",
		"lan":                      "lan",
		"internet":                 "internet",
		"build-internet":           "build_internet",
		"host-network":             "host_network",
		"restart":                  "restart_policy",
		"depends-on":               "depends_on",
		"files":                    "files",
		"shared-net":               "shared_net",
		"update-policy":            "update_policy",
		"tag-policy":               "tag_policy",
		"port":                     "container_port",
		"health-http-interval":     "health_http_interval_s",
		"health-http-timeout":      "health_http_timeout_s",
		"health-http-retries":      "health_http_retries",
		"health-exec-interval":     "health_exec_interval_s",
		"health-exec-timeout":      "health_exec_timeout_s",
		"health-exec-retries":      "health_exec_retries",
		"health-exec-start-period": "health_exec_start_period_s",
		"memory":                   "mem_limit_mb",
		"shm-size":                 "shm_size_mb",
		"replicas":                 "replicas",
		"cpus":                     "cpu_limit",
		"privileged":               "privileged",
		"schedule":                 "schedule",
		"trigger":                  "trigger",
		"timeout":                  "timeout_minutes",
	}
}

// healthStatus turns the --health-http-status string into the stored int:
// 200-599 as is, 1xx-5xx (any case) as 1-5, "" clears it.
func healthStatus(s string) (int, error) {
	if s == "" {
		return 0, nil
	}
	if len(s) == 3 && strings.EqualFold(s[1:], "xx") && s[0] >= '1' && s[0] <= '5' {
		return int(s[0] - '0'), nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 200 || n > 599 {
		return 0, errors.New("use a status code like 200 or a class like 2xx")
	}
	return n, nil
}

func (a *app) stackCommands() []*cobra.Command {
	return []*cobra.Command{
		a.stacks(),
		a.releases(),
		a.envs(),
		a.promote(),
		a.rollback(),
		a.tiles(),
		a.deploy(),
		a.restart(),
		a.logsWithSearch(),
		a.tileMetrics(),
		a.operated(),
		a.sliceTiles(),
		a.params(),
		a.volumes(),
		a.backups(),
	}
}

// at runs f with the path down to lv. The tile is the first arg when the
// verb's Use names it there ("get [tile]", "rename <tile> <name>", a slice
// tile's "get [slice]"); a verb
// whose first arg is something else ("domain add <host>") takes the tile
// from --tile or the link.
func (a *app) at(
	lv level,
	f func(c *cobra.Command, p string, args []string) error,
) func(*cobra.Command, []string) error {
	return func(c *cobra.Command, args []string) error {
		tile := ""
		if lv == atTile && len(args) > 0 && tileFirst(c.Use) {
			tile = args[0]
		}
		p, err := a.path(c, lv, tile)
		if err != nil {
			return err
		}
		return f(c, p, args)
	}
}

func tileFirst(use string) bool {
	f := strings.Fields(use)
	return len(f) > 1 && slices.Contains([]string{"[tile]", "<tile>", "[slice]", "<slice>"}, f[1])
}

// get is a leaf that shows one GET under lv.
func (a *app) get(use, op, short string, lv level, sub string, cols ...string) *cobra.Command {
	n := 0
	if lv == atTile {
		n = 1
	}
	return leaf(use, op, short, upTo(n), a.at(lv, func(_ *cobra.Command, p string, _ []string) error {
		v, err := a.call(GET, p+sub, nil)
		if err != nil {
			return err
		}
		return a.show(v, cols...)
	}))
}

// patch is a leaf that PATCHes {key: arg} at p.
func (a *app) patch(use, op, short string, lv level, key string) *cobra.Command {
	return leaf(use, op, short, exact(1), a.at(lv, func(_ *cobra.Command, p string, args []string) error {
		_, err := a.call(PATCH, p, map[string]string{key: args[0]})
		return err
	}))
}

// rename PATCHes a new name and prints the slug it gives, the handle the next
// command takes. The name is the last arg ("rename <tile> <name>").
func (a *app) rename(use, op, short string, lv level) *cobra.Command {
	n := strings.Count(use, " ")
	return leaf(use, op, short, exact(n), a.at(lv, func(_ *cobra.Command, p string, args []string) error {
		v, err := a.callAsk(PATCH, p, map[string]any{"name": args[n-1]})
		if err == nil {
			m, _ := v.(map[string]any)
			err = a.relink(p, cell(m["slug"]))
		}
		return a.renamed(v, err)
	}))
}

// relink moves every directory link on the row at p (/orgs/o/stacks/s...)
// to its new slug, as org rename moves the config's org.
func (a *app) relink(p, slug string) error {
	if slug == "" {
		return nil
	}
	seg := strings.Split(p, "/")
	var old []string
	for i := 4; i < len(seg); i += 2 {
		s, _ := url.PathUnescape(seg[i])
		old = append(old, s)
	}
	moved := false
	for d, l := range a.cfg.Links {
		chain := []*string{&l.Stack, &l.Env, &l.Tile}[:len(old)]
		same := true
		for i, s := range chain {
			same = same && *s == old[i]
		}
		if same {
			*chain[len(old)-1] = slug
			a.cfg.Links[d] = l
			moved = true
		}
	}
	if !moved {
		return nil
	}
	return a.save()
}

// renamed prints a renamed row's new slug (the row under --json).
func (a *app) renamed(v any, err error) error {
	if err != nil || a.json {
		if err == nil {
			err = a.show(v)
		}
		return err
	}
	m, _ := v.(map[string]any)
	a.say("slug: %s", cell(m["slug"]))
	return nil
}

// ---- stack ----

func (a *app) stacks() *cobra.Command {
	var desc string
	create := leaf("create <name>", "stack.create", "Make a stack", exact(1),
		a.at(atOrg, func(_ *cobra.Command, p string, args []string) error {
			v, err := a.call(POST, p+"/stacks", map[string]string{"name": args[0], "description": desc})
			if err != nil {
				return err
			}
			return a.show(v, stackCols...)
		}))
	create.Example = "  stkr stack create shop --desc \"The web shop\""
	create.Flags().StringVar(&desc, "desc", "", "a one-line description")
	var repo, branch, path, conn string
	var unbind bool
	configRepo := leaf("config-repo", "stack.config-repo,stack.get",
		"Show the stack's config repo; --repo binds one, --unbind drops it", exact(0),
		a.at(atStack, func(c *cobra.Command, p string, _ []string) error {
			cols := []string{"config_repo", "config_branch", "config_path", "config_connector_id"}
			switch bindMode(c, unbind) {
			case showBinding:
				v, err := a.call(GET, p, nil)
				if err != nil {
					return err
				}
				return a.show(v, cols...)
			case badBinding:
				return usage("pass --repo to bind a config repo, or --unbind to drop it")
			case dropBinding:
				if err := a.confirm("Unbind the stack's config repo? Pushes to it stop applying."); err != nil {
					return err
				}
				repo = ""
			}
			_, err := a.call(PUT, p+"/config-repo", map[string]string{
				"repo":         repo,
				"branch":       branch,
				"path":         path,
				"connector_id": conn,
			})
			if err != nil {
				return err
			}
			v, err := a.call(GET, p, nil)
			if err != nil {
				return err
			}
			return a.show(v, cols...)
		}))
	configRepo.Flags().StringVar(&repo, "repo", "", "the git URL to bind")
	configRepo.Flags().BoolVar(&unbind, "unbind", false, "drop the binding (asks first; -y skips)")
	configRepo.Flags().StringVar(&branch, "branch", "main", "the branch")
	configRepo.Flags().StringVar(&path, "path", "stackr-compose.yml", "the stack file in the repo")
	configRepo.Flags().StringVar(&conn, "connector", "", "the connector id (stkr org connectors ls)")

	return scoped(noun("stack", "Stacks",
		leaf("ls", "stack.list", "List stacks", exact(0),
			a.at(atOrg, func(_ *cobra.Command, p string, _ []string) error {
				v, err := a.call(GET, p+"/stacks", nil)
				if err != nil {
					return err
				}
				return a.show(v, stackCols...)
			})),
		a.get("get", "stack.get", "Show the stack", atStack, "", stackCols...),
		create,
		a.rename("rename <name>", "stack.update", "Rename the stack", atStack),
		a.stackExport(),
		configRepo,
		a.settingsCmd("stack.get,stack.settings", "Show or change the stack's settings defaults", atStack),
		waits(leaf("image-check", "stack.image-check",
			"Check the stack's images for a newer tag; a moved tag writes a release", exact(0),
			a.at(atStack, func(c *cobra.Command, p string, _ []string) error {
				return a.orgJob(c, POST, p+"/image-check", nil, "image check")
			}))),
		a.stackRm(),
	), false)
}

// stackRm deletes an empty stack, or with --cascade everything in it, in one
// job. The stack is the argument, --stack or the linked one.
func (a *app) stackRm() *cobra.Command {
	var cascade bool
	c := waits(leaf("rm [stack]", "stack.delete,stack.teardown",
		"Delete the stack; --cascade removes its tiles and environments too", upTo(1),
		named("stack", a.at(atStack, func(c *cobra.Command, p string, _ []string) error {
			if !cascade {
				if err := a.confirm("Remove stack " + last(p) + "? It must be empty of environments first; --cascade removes them."); err != nil {
					return err
				}
				_, err := a.call(DELETE, p, nil)
				return err
			}
			if err := a.confirm("Remove stack " + last(p) + " with every tile and environment in it? Volumes are kept until removed."); err != nil {
				return err
			}
			j, err := a.call(POST, p+"/teardown", map[string]string{"confirm": last(p)})
			if err != nil {
				return err
			}
			if id, _ := asMap(j)["id"].(string); id == "" { // an empty stack goes at once
				return nil
			}
			if nw, _ := c.Flags().GetBool("no-wait"); nw {
				return a.show(j, "id", "kind", "state")
			}
			base, err := a.orgPath()
			if err != nil {
				return err
			}
			return a.follow(base, j, "stack removal")
		}))))
	c.Flags().BoolVar(&cascade, "cascade", false, "remove the stack's tiles and environments first")
	return c
}

// named lets a scope flag be given as the command's one argument
// ("stack rm shop" for "stack rm --stack shop").
func named(flagName string, run func(*cobra.Command, []string) error) func(*cobra.Command, []string) error {
	return func(c *cobra.Command, args []string) error {
		if len(args) == 1 {
			if v := flag(c, flagName); v != "" && v != args[0] {
				return usage("give the %s once: as the argument or as --%s", flagName, flagName)
			}
			if err := c.Flags().Set(flagName, args[0]); err != nil {
				return err
			}
		}
		return run(c, args)
	}
}

func (a *app) releases() *cobra.Command {
	return scoped(noun("release", "Releases of the stack",
		a.releaseLs(),
		leaf("get <number>", "release.list,release.get", "Show a release and its pins", exact(1),
			a.at(atStack, func(c *cobra.Command, p string, args []string) error {
				id, err := a.release(c, args[0])
				if err != nil {
					return err
				}
				v, err := a.call(GET, p+"/releases/"+id, nil)
				if err != nil || a.json {
					if err == nil {
						err = a.show(v)
					}
					return err
				}
				m, _ := v.(map[string]any)
				if err := a.show(m["release"]); err != nil {
					return err
				}
				pins, _ := m["pins"].(map[string]any)
				rows := make([]any, 0, len(pins))
				for _, slug := range slices.Sorted(maps.Keys(pins)) {
					rows = append(rows, pins[slug])
				}
				_, _ = fmt.Fprintln(a.out)
				return a.show(rows, pinCols...)
			})),
	), false)
}

// ---- env ----

func (a *app) envs() *cobra.Command {
	var typ, base, color, createKind, fromKind, fromBranch, placement string
	var auto bool
	create := leaf("create <name>", "env.create", "Make an environment", exact(1),
		a.at(atStack, func(_ *cobra.Command, p string, args []string) error {
			body := map[string]any{
				"name":        args[0],
				"type":        typ,
				"color":       color,
				"from_kind":   createKind,
				"from_branch": fromBranch,
				"auto":        auto,
			}
			if base != "" {
				body["base_env_id"] = base
			}
			if placement != "" {
				body["placement"] = placement
			}
			v, err := a.call(POST, p+"/envs", body)
			if err != nil {
				return err
			}
			return a.show(v, envCols...)
		}))
	create.Example = "  stkr env create dev --stack shop --branch main\n  stkr env create staging --stack shop"
	create.Flags().StringVar(&typ, "type", "static", "static or ephemeral")
	create.Flags().StringVar(&base, "base", "", "the env id an ephemeral env copies")
	create.Flags().StringVar(&color, "color", "", "the panel colour")
	create.Flags().StringVar(&placement, "placement", "", "run it on this placement (default: the stack's or org's pin, else the default placement)")
	from := leaf("from", "env.from", "Set where the env's releases come from", exact(0),
		a.at(atEnv, func(_ *cobra.Command, p string, _ []string) error {
			_, err := a.call(PUT, p+"/from", map[string]any{"kind": fromKind, "branch": fromBranch, "auto": auto})
			return err
		}))
	create.Flags().StringVar(&createKind, "from-kind", "",
		"branch (builds a branch) or promote (takes releases by hand); default branch for the stack's first env, promote after")
	from.Flags().StringVar(&fromKind, "from-kind", "branch", "branch (builds a branch) or promote (takes releases by hand)")
	for _, c := range []*cobra.Command{create, from} {
		c.Flags().StringVar(&fromBranch, "branch", "", "the branch it builds")
		c.Flags().BoolVar(&auto, "auto", false, "deploy each new release on its own")
	}
	return scoped(noun("env", "Environments of the stack",
		a.envLs(),
		a.envLost(),
		a.envRestore(),
		a.envMove(),
		a.envMoveStatus(),
		a.envMoveCancel(),
		a.envMoveRecover(),
		a.get("ladder", "env.ladder", "List environments in promote order", atStack, "/ladder", envCols...),
		a.get("get", "env.get", "Show the environment", atEnv, "", envCols...),
		leaf("traffic", "env.traffic", "Show tile-to-tile traffic at the last 5 s sample", upTo(0),
			a.at(atEnv, func(_ *cobra.Command, p string, _ []string) error {
				v, err := a.call(GET, p+"/traffic", nil)
				if err != nil || a.json {
					if err == nil {
						err = a.show(v)
					}
					return err
				}
				rows, _ := v.([]any)
				for _, r := range rows {
					if m, ok := r.(map[string]any); ok {
						n, _ := m["bps"].(json.Number)
						bps, _ := n.Float64()
						m["bps"] = rate(bps)
					}
				}
				return a.show(v, "from_name", "to_name", "bps")
			})),
		create,
		a.rename("rename <name>", "env.update", "Rename the environment", atEnv),
		a.patch("color <color>", "env.update", "Set the environment's panel colour", atEnv, "color"),
		from,
		a.envLock(true),
		a.envLock(false),
		a.envSync(),
		a.settingsCmd("env.get,env.settings", "Show or change the environment's settings defaults", atEnv),
		leaf("reorder <env>...", "env.list,env.reorder", "Set the promote order, bottom rung first", atLeast(1),
			a.at(atStack, func(_ *cobra.Command, p string, args []string) error {
				slugs := make([]string, 0, len(args))
				for _, n := range args {
					e, err := a.find(p+"/envs", "environment", n, "slug", "name", "id")
					if err != nil {
						return err
					}
					slugs = append(slugs, cell(e["slug"]))
				}
				_, err := a.call(PUT, p+"/envs-order", map[string]any{"slugs": slugs})
				return err
			})),
		a.envNetworkUpgrade(),
		leaf("rm [env]", "env.delete", "Delete the environment", upTo(1),
			named("env", a.at(atEnv, func(c *cobra.Command, p string, _ []string) error {
				if err := a.confirm("Remove environment " + last(p) + "? It must be empty of tiles first."); err != nil {
					return err
				}
				_, err := a.call(DELETE, p, nil)
				return err
			}))),
	), false)
}

// ---- promote ----

// showPlan reads the plan at path and prints it (the body with --json); it
// returns can_deploy and the plan for a caller that reads it further.
func (a *app) showPlan(path string) (bool, map[string]any, error) {
	v, ok, pl, err := a.fetchPlan(path)
	if err != nil {
		return false, nil, err
	}
	if a.json {
		return ok, pl, a.show(v)
	}
	a.changes(pl, "warnings", "blockers")
	return ok, pl, nil
}

// fetchPlan reads a plan without printing it.
func (a *app) fetchPlan(path string) (any, bool, map[string]any, error) {
	v, err := a.call(GET, path, nil)
	if err != nil {
		return nil, false, nil, err
	}
	m, _ := v.(map[string]any)
	ok, _ := m["can_deploy"].(bool)
	pl, _ := m["plan"].(map[string]any)
	return v, ok, pl, nil
}

// changes prints a plan's changes as a table, then each line of lists
// (a plan's warnings, notes, blockers) on stderr.
func (a *app) changes(pl map[string]any, lists ...string) {
	a.planShown = true
	changes, _ := pl["changes"].([]any)
	rows := make([][]string, 0, len(changes))
	for _, c := range changes {
		ch, _ := c.(map[string]any)
		rows = append(rows, []string{
			cell(ch["kind"]),
			cell(ch["tile"]),
			cell(ch["field"]),
			cell(ch["old"]),
			cell(ch["new"]),
			cell(ch["note"]),
		})
	}
	if len(rows) > 0 { // no empty-table "(none)" above a lone blocker
		a.table([]string{"change", "tile", "field", "old", "new", "note"}, rows)
	}
	for _, list := range lists {
		xs, _ := pl[list].([]any)
		for _, x := range xs {
			_, _ = fmt.Fprintf(a.errw, "%s: %s\n", strings.TrimSuffix(list, "s"), cell(x))
		}
	}
}

func (a *app) promote() *cobra.Command {
	var dry, moveEnv, keepDNS bool
	var destination, review string
	var remove []string
	c := waits(leaf("promote <release>", "release.list,promote.plan,promote.run,promote.move-plan,promote.move-run,env.backup-move-status",
		"Promote a release (number or id) into --env: prints the plan, then asks", exact(1),
		a.at(atEnv, func(c *cobra.Command, p string, args []string) error {
			if moveEnv {
				return a.moveAndPromote(c, p, args[0], promoteMoveOptions{
					planOnly: dry, keepDNS: keepDNS, destination: destination, review: review, remove: remove,
				})
			}
			if keepDNS || destination != "" || review != "" {
				return usage("--keep-dns, --backup-destination and --move-review require --move")
			}
			return a.move(c, p, args[0], dry, "promote",
				fmt.Sprintf("Promote release %s to %s?", args[0], last(p)), remove)
		})))
	c.Example = "  stkr promote 7 --stack shop --env prod\n  stkr promote 7 --stack shop --env prod --dry-run\n  stkr promote 7 --stack shop --env prod --move --dry-run"
	c.Flags().BoolVar(&dry, "dry-run", false, "print the plan and change nothing")
	c.Flags().BoolVar(&moveEnv, "move", false, "review and confirm the environment move required by this release")
	c.Flags().BoolVar(&keepDNS, "keep-dns", false, "leave managed DNS records as they are during the move")
	c.Flags().StringVar(&destination, "backup-destination", "", "destination ID for the move backups")
	c.Flags().StringVar(&review, "move-review", "", "require the fingerprint from an earlier combined review")
	c.Flags().StringArrayVar(&remove, "remove", nil, "tick a removal row to apply it (repeatable; the plan lists the keys)")
	return scoped(c, false)
}

func (a *app) rollback() *cobra.Command {
	var tag string
	var dry bool
	c := waits(leaf("rollback", "release.list,promote.plan,promote.rollback",
		"Put --env back on an earlier release: prints the plan, then asks", exact(0),
		a.at(atEnv, func(c *cobra.Command, p string, _ []string) error {
			if tag == "" {
				return usage("--tag is required: the last good release is a judgement (stkr release ls lists them)")
			}
			return a.move(c, p, tag, dry, "rollback",
				fmt.Sprintf("Roll %s back to release %s?", last(p), tag), nil)
		})))
	c.Flags().StringVar(&tag, "tag", "", "the release to go back to (number or id); required")
	c.Flags().BoolVar(&dry, "dry-run", false, "print the plan and change nothing")
	return scoped(c, false)
}

// move is promote and rollback, one server path (B2): the plan, a refusal
// on blockers, then a yes before anything deploys. -y answers for CI.
func (a *app) move(c *cobra.Command, p, release string, dry bool, verb, question string, remove []string) error {
	rel, err := a.release(c, release)
	if err != nil {
		return err
	}
	ok, pl, err := a.showPlan(p + "/plan/" + rel)
	if err != nil {
		return err
	}
	if verb == "promote" && !a.json {
		a.review(pl)
	}
	changes, _ := pl["changes"].([]any)
	blockers, _ := pl["blockers"].([]any)
	if unsettled, _ := pl["unsettled"].(bool); len(changes) == 0 && len(blockers) == 0 && !unsettled {
		if !a.json {
			_, _ = fmt.Fprintf(a.errw, "nothing to change: %s already runs release %s\n", last(p), release)
		}
		return nil
	}
	if dry {
		return nil
	}
	if !ok {
		return fmt.Errorf("the %s is blocked; see the blockers above", verb)
	}
	var body any
	if len(remove) > 0 {
		keys := removalKeys(pl)
		for _, k := range remove {
			if !slices.Contains(keys, k) {
				return usage("--remove %s is no removal row of this plan (rows: %s)", k, cmpJoin(keys))
			}
		}
		body = map[string]any{"ticked": remove}
	}
	if code, _ := pl["opens_code"].(string); code != "" {
		// the person sees what opens before the yes; the code ties the yes to exactly that list
		a.say("%s", "These private sites become public:")
		for _, h := range asList(pl["opens"]) {
			a.say("  %s", cell(h))
		}
		m, _ := body.(map[string]any)
		if m == nil {
			m = map[string]any{}
		}
		m["confirm"] = code
		body = m
	}
	if err := a.confirm(question); err != nil {
		return err
	}
	return a.orgJob(c, POST, p+"/"+verb+"/"+rel, body, verb)
}

// envSync is promote's shape for setup: the plan, a refusal on blockers, a
// yes, then the job. --tile syncs only the named tagged tiles.
func (a *app) envSync() *cobra.Command {
	var from string
	var tiles []string
	var dry bool
	c := waits(leaf("sync", "sync.plan,sync.run",
		"Make --env match another env's setup (tiles, settings, params, volumes): prints the plan, then asks", exact(0),
		a.at(atEnv, func(c *cobra.Command, p string, _ []string) error {
			if from == "" {
				return usage("--from is required: the env to sync from")
			}
			for i, t := range tiles {
				tiles[i] = strings.TrimSpace(t)
			}
			tiles = slices.DeleteFunc(tiles, func(t string) bool { return t == "" })
			path := p + "/sync-plan/" + url.PathEscape(from)
			var ok bool
			var pl map[string]any
			var err error
			if len(tiles) == 0 {
				ok, pl, err = a.showPlan(path)
			} else {
				_, _, pl, err = a.fetchPlan(path)
			}
			if err != nil {
				return err
			}
			if len(tiles) > 0 {
				tagged := map[string]bool{}
				for _, t := range syncTiles(pl) {
					tagged[cell(t["slug"])] = true
				}
				named := map[string]bool{}
				for _, n := range tiles {
					if !tagged[n] {
						return usage("no changes for tile %s", n)
					}
					named[n] = true
				}
				var drop []string
				for _, s := range slices.Sorted(maps.Keys(tagged)) {
					if !named[s] {
						drop = append(drop, s)
					}
				}
				if ok, pl, err = a.showPlan(path + "?drop=" + url.QueryEscape(strings.Join(drop, ","))); err != nil {
					return err
				}
			}
			changes, _ := pl["changes"].([]any)
			blockers, _ := pl["blockers"].([]any)
			empty := len(changes) == 0 && len(blockers) == 0
			if dry {
				if empty && !a.json {
					a.say("nothing to sync")
				}
				return nil
			}
			if !ok {
				if empty {
					return errors.New("nothing to sync")
				}
				return errors.New("the sync is blocked; see the blockers above")
			}
			keep := []string{}
			for _, t := range syncTiles(pl) {
				if d, _ := t["dropped"].(bool); !d {
					keep = append(keep, cell(t["slug"]))
				}
			}
			noun := "tiles"
			if len(keep) == 1 {
				noun = "tile"
			}
			if err := a.confirm(fmt.Sprintf("Sync %d %s from %s into %s?", len(keep), noun, from, last(p))); err != nil {
				return err
			}
			return a.orgJob(c, POST, p+"/sync/"+url.PathEscape(from),
				map[string]any{"keep": keep, "sig": pl["sig"]}, "sync")
		})))
	c.Example = "  stkr env sync --from dev --stack shop --env staging\n  stkr env sync --from dev --stack shop --env staging --tile api"
	c.Flags().StringVar(&from, "from", "", "the env of the stack to sync from (slug); required")
	c.Flags().StringSliceVar(&tiles, "tile", nil, "sync only these tiles (slugs, comma list)")
	c.Flags().BoolVar(&dry, "dry-run", false, "print the plan and change nothing")
	return c
}

// envNetworkUpgrade rebuilds the env's old networks; it asks first, naming
// the other envs that restart with it.
func (a *app) envNetworkUpgrade() *cobra.Command {
	return waitFlag(leaf("network-upgrade [env]", "env.network,env.network-upgrade",
		"One-time network upgrade so a tile can run without internet; restarts the env's tiles", upTo(1),
		named("env", a.at(atEnv, func(c *cobra.Command, p string, _ []string) error {
			v, err := a.call(GET, p+"/network", nil)
			if err != nil {
				return err
			}
			m, _ := v.(map[string]any)
			if needed, _ := m["needed"].(bool); !needed {
				if !a.json {
					a.say("nothing to upgrade")
				}
				return nil
			}
			if err := a.confirm(cell(m["message"]) + " Continue?"); err != nil {
				return err
			}
			v, err = a.call(POST, p+"/network-upgrade", nil)
			if err != nil {
				return err
			}
			return a.redeploying(c, v)
		}))))
}

// syncTiles is the tagged tiles of a sync plan.
func syncTiles(pl map[string]any) []map[string]any {
	var out []map[string]any
	xs, _ := pl["tiles"].([]any)
	for _, x := range xs {
		if m, ok := x.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// ---- tile ----

func (a *app) tileJob(method, use, op, short, sub, what, q string) *cobra.Command {
	return scoped(waits(leaf(use, op, short, upTo(1), a.at(atTile, func(c *cobra.Command, p string, _ []string) error {
		if q != "" {
			if err := a.confirm(fmt.Sprintf(q, last(p))); err != nil {
				return err
			}
		}
		return a.orgJob(c, method, p+sub, nil, what)
	}))), true)
}

// tileRm asks the server's own question for a slice whose data is dropped
// after a backup.
func (a *app) tileRm() *cobra.Command {
	return scoped(waits(leaf("rm [tile]", "tile.delete,slice.get", "Remove a tile", upTo(1),
		a.at(atTile, func(c *cobra.Command, p string, _ []string) error {
			if !a.yes {
				q := "Remove tile " + last(p) + " and its containers? Its volumes are kept until removed."
				// refused for any tile that is not a slice: the usual question
				if v, err := a.call(GET, p+"/slice", nil); err == nil {
					if m, _ := v.(map[string]any); cell(m["remove_confirm"]) != "" {
						q = cell(m["remove_confirm"])
					}
				}
				if err := a.confirm(q); err != nil {
					return err
				}
			}
			return a.orgJob(c, DELETE, p, nil, "removal")
		}))), true)
}

func (a *app) deploy() *cobra.Command {
	return a.tileJob(POST, "deploy [tile]", "tile.deploy", "Deploy the tile and follow it", "/deploy", "deploy", "")
}

func (a *app) restart() *cobra.Command {
	return a.tileJob(POST, "restart [tile]", "tile.restart", "Restart the tile's containers", "/restart", "restart", "")
}

func (a *app) logs() *cobra.Command {
	var follow bool
	var tail int
	var container, run string
	c := leaf(
		"logs [tile]",
		"tile.logs,tile.logs-stream",
		"Print a replica's or a run's log; --follow streams it",
		upTo(1),
		a.at(atTile, func(_ *cobra.Command, p string, _ []string) error {
			q := fmt.Sprintf("?run=%s&tail=%d", url.QueryEscape(run), tail)
			if run == "" {
				q = fmt.Sprintf("?container=%s&tail=%d", url.QueryEscape(container), tail)
			}
			if !follow {
				v, err := a.call(GET, p+"/logs"+q, nil)
				if err != nil {
					return err
				}
				m, _ := v.(map[string]any)
				if a.json { // NDJSON, the shape --follow streams
					if s, _ := m["log"].(string); s == "" {
						return nil
					}
					for _, l := range strings.Split(strings.TrimSuffix(cell(m["log"]), "\n"), "\n") {
						b, _ := json.Marshal(l)
						if _, err := fmt.Fprintf(a.out, "{\"line\":%s}\n", b); err != nil {
							return err
						}
					}
					return nil
				}
				_, err = fmt.Fprint(a.out, m["log"])
				return err
			}
			res, err := a.request(GET, p+"/logs/stream"+q, nil)
			if err != nil {
				return err
			}
			defer func() { _ = res.Body.Close() }()
			err = events(res.Body, func(name string, data []byte) (bool, error) {
				if name != "line" {
					return name == "end", nil
				}
				if a.json { // NDJSON: one {"line": …} per line
					_, err := fmt.Fprintf(a.out, "{\"line\":%s}\n", data)
					return false, err
				}
				var s string
				_ = json.Unmarshal(data, &s)
				_, err := fmt.Fprintln(a.out, s)
				return false, err
			})
			if a.ctx.Err() != nil {
				return nil // Ctrl-C ends a follow; nothing to report
			}
			return err
		}),
	)
	c.Flags().BoolVarP(&follow, "follow", "f", false, "keep streaming")
	c.Flags().IntVar(&tail, "tail", 200, "lines of history")
	c.Flags().StringVar(&container, "container", "", "the replica (default: a running one)")
	c.Flags().StringVar(&run, "run", "", "a cron or function run's log instead (stkr tile runs lists them)")
	return scoped(c, true)
}

// ---- runs (cron and function tiles) ----

// runNow queues a run and follows its job; a run refused because the last
// one is still going prints the cancelled row and fails.
func (a *app) runNow() *cobra.Command {
	return scoped(waits(leaf("run [tile]", "tile.run", "Run a cron or function tile now and follow it", upTo(1),
		a.at(atTile, func(c *cobra.Command, p string, _ []string) error {
			v, err := a.call(POST, p+"/run", nil)
			if err != nil {
				return err
			}
			m, _ := v.(map[string]any)
			r, _ := m["run"].(map[string]any)
			if m["job"] == nil {
				return fmt.Errorf("run %s %s: %s", cell(r["id"]), cell(r["status"]), cell(r["reason"]))
			}
			_, _ = fmt.Fprintf(a.errw, "run %s: stkr tile logs --run %s\n", cell(r["id"]), cell(r["id"]))
			if nw, _ := c.Flags().GetBool("no-wait"); nw {
				return a.show(r, tileRunCols...)
			}
			base, err := a.orgPath()
			if err != nil {
				return err
			}
			return a.follow(base, m["job"], "run")
		}))), true)
}

func (a *app) pause(use, short string, paused bool) *cobra.Command {
	return scoped(leaf(use, "tile.pause", short, upTo(1),
		a.at(atTile, func(_ *cobra.Command, p string, _ []string) error {
			v, err := a.call(POST, p+"/pause", map[string]bool{"paused": paused})
			if err != nil {
				return err
			}
			return a.show(v, tileCols...)
		})), true)
}

// runs lists the tile's runs; --run shows one.
func (a *app) runs() *cobra.Command {
	var run string
	c := leaf(
		"runs [tile]",
		"run.list,run.get",
		"List a cron or function tile's runs, newest first; --run shows one",
		upTo(1),
		a.at(atTile, func(_ *cobra.Command, p string, _ []string) error {
			sub := "/runs"
			if run != "" {
				sub += "/" + url.PathEscape(run)
			}
			v, err := a.call(GET, p+sub, nil)
			if err != nil {
				return err
			}
			return a.show(v, tileRunCols...)
		}),
	)
	c.Flags().StringVar(&run, "run", "", "the run id")
	return scoped(c, true)
}

// stop stops the tile's containers (a cron pauses instead); --run stops one run.
func (a *app) stop() *cobra.Command {
	var run string
	c := waits(leaf(
		"stop [tile]",
		"tile.stop,run.stop",
		"Stop the tile's containers; --run stops one run of a cron or function",
		upTo(1),
		a.at(atTile, func(c *cobra.Command, p string, _ []string) error {
			if run != "" {
				_, err := a.call(DELETE, p+"/runs/"+url.PathEscape(run), nil)
				return err
			}
			return a.orgJob(c, POST, p+"/stop", nil, "stop")
		}),
	))
	c.Flags().StringVar(&run, "run", "", "the run to stop")
	return scoped(c, true)
}

// firstReplica is the tile's first container, from its status.
func (a *app) firstReplica(p string) (string, error) {
	v, err := a.call(GET, p+"/status", nil)
	if err != nil {
		return "", err
	}
	m, _ := v.(map[string]any)
	rs, _ := m["replicas"].([]any)
	if len(rs) == 0 {
		return "", errors.New("the tile has no running replica")
	}
	r, _ := rs[0].(map[string]any)
	return cell(r["id"]), nil
}

// fileHint warns on stderr, after a tile is added by hand to the env at
// envPath, when its stack runs from a stack file. Best effort: a failed
// read prints nothing.
func (a *app) fileHint(envPath string) {
	stack, _, _ := strings.Cut(envPath, "/envs/")
	v, err := a.call(GET, stack, nil)
	if m, _ := v.(map[string]any); err == nil && m["config_repo"] != nil && m["config_repo"] != "" {
		_, _ = fmt.Fprintln(a.errw, "This stack runs from its stack file. The next promote removes apps that are not in it.")
	}
}

func (a *app) tiles() *cobra.Command {
	var kind string
	create := leaf("create <name>", "tile.create", "Make a tile in --env", exact(1), nil)
	createKeys := tileFlags(create)
	create.Example = "  stkr tile create api --stack shop --env dev --image nginx:1.27"
	create.Flags().StringVar(&kind, "kind", "image", "image, service (built from git), cron or function")
	create.RunE = a.at(atEnv, func(c *cobra.Command, p string, args []string) error {
		body, err := changed(c, createKeys)
		if err != nil {
			return err
		}
		if body == nil {
			body = map[string]any{}
		}
		body["name"], body["kind"] = args[0], kind
		v, err := a.call(POST, p+"/tiles", body)
		if err != nil {
			return err
		}
		a.fileHint(p)
		return a.show(v, tileCols...)
	})
	set := leaf("set [tile]", "tile.update", "Change tile settings; only the flags given are sent", upTo(1), nil)
	set.Example = "  stkr tile set api --stack shop --env dev --image nginx:1.28"
	setKeys := tileFlags(set)
	set.RunE = a.at(atTile, func(c *cobra.Command, p string, _ []string) error {
		body, err := changed(c, setKeys)
		if err != nil {
			return err
		}
		if body == nil {
			return usage("nothing to set; pass a flag (stkr tile set --help lists them)")
		}
		v, err := a.call(PATCH, p, body)
		if err != nil {
			return err
		}
		m, _ := v.(map[string]any)
		j, hasJob := m["job"].(map[string]any)
		wait, _ := c.Flags().GetBool("wait")
		if hasJob && !wait {
			_, _ = fmt.Fprintf(a.errw, "redeploying: stkr job log %s --follow\n", cell(j["id"]))
		}
		if a.json && hasJob {
			err = a.show(m) // the tile and the job, so CI can follow it
		} else {
			err = a.show(m["tile"], tileCols...)
		}
		if err != nil || !hasJob || !wait {
			return err
		}
		base, err := a.orgPath()
		if err != nil {
			return err
		}
		return a.follow(base, j, "redeploy")
	})
	waitFlag(set)
	var exCont, exLimit string
	var exStdin bool
	exec := leaf(
		"exec [tile] -- <cmd>...",
		"tile.status,tile.exec",
		"Run a command in a replica; stdin is closed unless -i (stkr ssh opens a shell)",
		atLeast(1),
		nil,
	)
	exec.RunE = func(c *cobra.Command, args []string) error {
		tile, argv := "", args
		if n := c.ArgsLenAtDash(); n > 0 {
			tile, argv = args[0], args[n:]
		}
		if len(argv) == 0 {
			return usage("no command; stkr tile exec [tile] -- <cmd>...")
		}
		p, err := a.path(c, atTile, tile)
		if err != nil {
			return err
		}
		if exCont == "" {
			if exCont, err = a.firstReplica(p); err != nil {
				return err
			}
		}
		q := url.Values{"container": {exCont}, "cmd": argv}
		if exLimit == "" && exStdin {
			exLimit = "1h" // a piped restore or import outlives the 50s default
		}
		if exLimit != "" {
			q.Set("timeout", exLimit)
		}
		var in io.Reader = strings.NewReader("") // EOF at once: a command that reads stdin never waits on it
		if exStdin {
			in = a.in
		}
		res, err := a.request(POST, p+"/exec?"+q.Encode(), in)
		if err != nil {
			return err
		}
		defer func() { _ = res.Body.Close() }()
		if _, err := io.Copy(a.out, res.Body); err != nil {
			return err
		}
		if code, _ := strconv.Atoi(res.Trailer.Get("X-Exit-Code")); code != 0 {
			return exitErr(code)
		}
		return nil
	}
	exec.Flags().StringVar(&exCont, "container", "", "the replica (default: a running one)")
	exec.Flags().BoolVarP(&exStdin, "stdin", "i", false, "send stdin to the command (until its EOF)")
	exec.Flags().StringVar(&exLimit, "timeout", "", "stop the command after this long, e.g. 5m (default 50s, 1h with -i; max 1h)")

	return scoped(noun("tile", "Tiles: the deployed units",
		a.get("ls", "tile.list", "List the env's tiles", atEnv, "/tiles", tileCols...),
		a.get("get [tile]", "tile.get", "Show a tile", atTile, ""),
		create,
		set,
		a.rename("rename <tile> <name>", "tile.update", "Rename a tile", atTile),
		a.tileRm(),
		a.deploy(),
		a.tileJob(POST, "rebuild [tile]", "tile.rebuild", "Build the running commit without the build cache and deploy it", "/rebuild", "rebuild", ""),
		a.restart(),
		a.stop(),
		a.tileJob(POST, "start [tile]", "tile.start", "Start the tile's containers", "/start", "start", ""),
		a.tileJob(
			POST,
			"image-check [tile]",
			"tile.image-check",
			"Check the tile's image for a newer tag; a moved tag writes a release",
			"/image-check",
			"image check",
			"",
		),
		leaf("status [tile]", "tile.status", "Show the tile's state and replicas", upTo(1),
			a.at(atTile, func(_ *cobra.Command, p string, _ []string) error {
				v, err := a.call(GET, p+"/status", nil)
				if err != nil || a.json {
					if err == nil {
						err = a.show(v)
					}
					return err
				}
				m, _ := v.(map[string]any)
				if j, ok := m["last_job"].(map[string]any); ok {
					m["last_job"] = cell(j["kind"]) + " " + cell(j["state"]) + " " + cell(j["id"])
					if e, _ := j["error"].(string); e != "" {
						m["last_job"] = cell(m["last_job"]) + ": " + e
					}
				}
				if r, ok := m["last_run"].(map[string]any); ok {
					m["last_run"] = cell(r["status"]) + " " + cell(r["trigger"]) + " " + cell(r["id"])
				}
				rs, _ := m["replicas"].([]any)
				ids := make([]string, 0, len(rs))
				for _, r := range rs {
					c, _ := r.(map[string]any)
					ids = append(ids, cell(c["id"]))
				}
				m["replicas"] = strings.Join(ids, " ")
				return a.show(m, "word", "replicas", "last_job", "last_run", "next_run", "paused")
			})),
		a.logs(),
		a.tileMetrics(),
		a.forward(),
		exec,
		a.ssh(),
		a.runNow(),
		a.pause("pause [tile]", "Pause a cron tile's schedule", true),
		a.pause("resume [tile]", "Resume a cron tile's schedule", false),
		a.runs(),
		a.get("jobs [tile]", "tile.jobs", "List the tile's recent jobs", atTile, "/jobs", jobCols...),
		a.domains(),
		a.sliceAccess(),
	), true)
}

// guardFlags writes --through and --allow under the body's proxy object, the
// rest of it kept.
func guardFlags(c *cobra.Command, body map[string]any) {
	th, al := c.Flags().Changed("through"), c.Flags().Changed("allow")
	if !th && !al {
		return
	}
	px, _ := body["proxy"].(map[string]any)
	if px == nil {
		px = map[string]any{}
	}
	if th {
		px["through"], _ = c.Flags().GetString("through")
	}
	if al {
		px["allow"], _ = c.Flags().GetStringArray("allow")
	}
	body["proxy"] = px
}

func (a *app) domains() *cobra.Command {
	domainFlags := func(c *cobra.Command) map[string]string {
		c.Flags().String("path", "", "a path prefix")
		c.Flags().Int("port", 0, "the container port (0: the tile's)")
		c.Flags().Bool("https", true, "serve HTTPS")
		c.Flags().Bool("force-https", true, "redirect HTTP to HTTPS")
		c.Flags().String("redirect-to", "", "redirect every request here")
		c.Flags().String("through", "", "server, direct or proxy: whether visitors must come through the trusted proxies")
		c.Flags().String("tile-ingress", "", "the ingress visitors come through: direct, or one the domain's connection offers (empty on set: the domain's default)")
		c.Flags().StringArray("allow", nil, "who may visit: an address, a range, a ${{ params.* }} ref or anyone; repeat for more")
		return map[string]string{
			"path":         "path",
			"port":         "port",
			"https":        "https",
			"force-https":  "force_https",
			"redirect-to":  "redirect_to",
			"tile-ingress": "tile_ingress",
		}
	}
	add := leaf("add [host]", "domain.attach", "Route a host to the tile; --auto names one under the nearest domain resource, --domain one in a managed domain", upTo(1), nil)
	addKeys := domainFlags(add)
	addKeys["replace"] = "replace"
	var auto, noWait bool
	var managed, sub string
	add.Flags().BoolVar(&noWait, "no-wait", false, "return once the domain is saved, not after the proxy update")
	add.Flags().BoolVar(&auto, "auto", false, "take the generated name under the nearest domain resource, like the panel's Add auto domain")
	add.Flags().StringVar(&managed, "domain", "", "a managed domain (stkr tile domain managed lists them); stackr sets its DNS")
	add.Flags().StringVar(&sub, "sub", "", "the subdomain in --domain (none: the domain itself)")
	add.Flags().Bool("replace", false, "take over a DNS record stackr did not create on the name")
	add.RunE = a.at(atTile, func(c *cobra.Command, p string, args []string) error {
		ways := 0
		for _, on := range []bool{auto, len(args) == 1, managed != ""} {
			if on {
				ways++
			}
		}
		if ways != 1 || sub != "" && managed == "" {
			return usage("give a host, --domain (and --sub) for a managed domain, or --auto for a generated one")
		}
		body, err := changed(c, addKeys)
		if err != nil {
			return err
		}
		if body == nil {
			body = map[string]any{}
		}
		switch {
		case auto:
			body["auto"] = true
		case managed != "":
			body["domain"], body["sub"] = managed, sub
		default:
			body["host"] = args[0]
		}
		guardFlags(c, body)
		v, err := a.callAsk(POST, p+"/domains"+waitQuery(noWait), body)
		if err != nil {
			return err
		}
		return a.show(v, domainCols...)
	})
	set := leaf(
		"set <host>",
		"domain.list,domain.update",
		"Change a domain; only the flags given change",
		exact(1),
		nil,
	)
	setKeys := domainFlags(set)
	set.Flags().String("host", "", "move the domain to this host")
	set.Flags().Bool("replace", false, "take over a DNS record stackr did not create on the new host's name")
	setKeys["host"], setKeys["replace"] = "host", "replace"
	set.RunE = a.at(atTile, func(c *cobra.Command, p string, args []string) error {
		ch, err := changed(c, setKeys)
		guard := c.Flags().Changed("through") || c.Flags().Changed("allow")
		if err != nil || ch == nil && !guard {
			if err == nil {
				err = usage("nothing to set; pass a flag (stkr tile domain set --help)")
			}
			return err
		}
		cur, err := a.find(p+"/domains", "domain", args[0], "host", "id")
		if err != nil {
			return err
		}
		body := map[string]any{
			"host":        cur["host"],
			"path":        cur["path"],
			"port":        cur["container_port"],
			"https":       cur["https"],
			"force_https": cur["force_https"],
			"redirect_to": cur["redirect_to"],
		}
		if v, ok := cur["tile_ingress"]; ok { // an older panel refuses a key it does not know
			body["tile_ingress"] = v
		}
		if pj, _ := cur["proxy_json"].(string); pj != "" {
			var x any
			if json.Unmarshal([]byte(pj), &x) == nil {
				body["proxy"] = x
			}
		}
		for k, v := range ch {
			body[k] = v
		}
		guardFlags(c, body)
		v, err := a.callAsk(PUT, p+"/domains/"+cell(cur["id"]), body)
		if err != nil {
			return err
		}
		return a.show(v, domainCols...)
	})
	var file string
	caddy := leaf(
		"caddy <host>",
		"domain.list,domain.raw-caddy",
		"Set a domain's raw Caddy config (admin); -f - reads stdin, empty clears",
		exact(1),
		a.at(atTile, func(_ *cobra.Command, p string, args []string) error {
			raw, err := readFile(a, file)
			if err != nil {
				return err
			}
			cur, err := a.find(p+"/domains", "domain", args[0], "host", "id")
			if err != nil {
				return err
			}
			_, err = a.call(
				PUT,
				p+"/domains/"+cell(cur["id"])+"/raw-caddy",
				map[string]string{"raw_caddy": string(raw)},
			)
			return err
		}),
	)
	caddy.Flags().StringVarP(&file, "file", "f", "", "the Caddy JSON (\"-\" for stdin; empty clears)")
	var rmNoWait bool
	rm := leaf("rm <host>", "domain.list,domain.detach", "Stop routing a host to the tile", exact(1),
		a.at(atTile, func(_ *cobra.Command, p string, args []string) error {
			cur, err := a.find(p+"/domains", "domain", args[0], "host", "id")
			if err != nil {
				return err
			}
			if err := a.confirm("Remove domain " + args[0] + "? It stops routing at once."); err != nil {
				return err
			}
			if _, err = a.call(DELETE, p+"/domains/"+cell(cur["id"])+waitQuery(rmNoWait), nil); err != nil {
				return err
			}
			a.say("%s: removed", args[0])
			return nil
		}))
	rm.Flags().BoolVar(&rmNoWait, "no-wait", false, "return once the domain is removed, not after the proxy update")
	return noun("domain", "The tile's domains",
		a.get("ls [tile]", "domain.list", "List the tile's domains", atTile, "/domains", domainCols...),
		a.get("managed [tile]", "domain.managed", "List the managed domains the tile's domains may sit in", atTile, "/managed-domains"),
		add,
		set,
		caddy,
		a.tileRecords(),
		rm,
	)
}

// allow edits an operated tile's allow list: --add and --rm read the list
// and send it whole; --set replaces it after printing the diff and asking.
func (a *app) allow() *cobra.Command {
	var add, rm, set []string
	c := leaf(
		"allow <tile>",
		"operated.allow,tile.get,operated.list",
		"Edit who outside the env may cut slices from an operated tile (org:stack:env:tile patterns)",
		exact(1),
		nil,
	)
	c.Flags().StringArrayVar(&add, "add", nil, "add a pattern, e.g. acme:shop:*")
	c.Flags().StringArrayVar(&rm, "rm", nil, "remove a pattern")
	c.Flags().StringArrayVar(&set, "set", nil, "replace the list (--set '' empties it)")
	c.RunE = a.at(atTile, func(c *cobra.Command, p string, _ []string) error {
		replace := c.Flags().Changed("set")
		if len(add) == 0 && len(rm) == 0 && !replace {
			return usage("give --add, --rm or --set")
		}
		m, err := a.operatedOf(c, p)
		if err != nil {
			return err
		}
		cur, _ := m["allow"].([]any)
		list := []string{}
		for _, x := range cur {
			list = append(list, cell(x))
		}
		if replace {
			old := list
			list = []string{}
			for _, s := range set {
				if s != "" {
					list = append(list, s)
				}
			}
			var rows [][]string
			for _, s := range old {
				if !slices.Contains(list, s) {
					rows = append(rows, []string{"remove", s})
				}
			}
			for _, s := range list {
				if !slices.Contains(old, s) {
					rows = append(rows, []string{"add", s})
				}
			}
			if !a.json {
				a.table([]string{"change", "pattern"}, rows)
			}
			if err := a.confirm("Replace the allow list of " + last(p) + "?"); err != nil {
				return err
			}
		}
		for _, s := range add {
			if !slices.Contains(list, s) {
				list = append(list, s)
			}
		}
		for _, s := range rm {
			i := slices.Index(list, s)
			if i < 0 {
				return usage("%s is not in the allow list", s)
			}
			list = slices.Delete(list, i, i+1)
		}
		v, err := a.call(PUT, p+"/allow", map[string]any{"allow": list})
		if err != nil {
			return err
		}
		return a.show(v, operatedCols...)
	})
	return c
}

// pitr turns point-in-time recovery on or off for a postgres instance. It
// restarts the database once: that is when archiving starts or stops.
func (a *app) pitr() *cobra.Command {
	var days string
	c := leaf(
		"set <tile>",
		"operated.pitr",
		"(postgres) Turn point-in-time recovery on (--days N) or off (--days off); restarts it once",
		exact(1),
		nil,
	)
	c.Flags().StringVar(&days, "days", "", "the recovery window in days, or off")
	c.RunE = a.at(atTile, func(c *cobra.Command, p string, _ []string) error {
		n := 0
		switch days {
		case "":
			return usage("give --days N or --days off")
		case "off":
		default:
			var err error
			if n, err = strconv.Atoi(days); err != nil || n < 1 {
				return usage("--days is a number of days, or off")
			}
		}
		q := "Restart " + last(p) + " to stop archiving? Archived objects stay on the destination."
		if n > 0 {
			q = "Restart " + last(p) + " to start archiving? The database is down for a few seconds."
		}
		if err := a.confirm(q); err != nil {
			return err
		}
		return a.orgJob(c, PUT, p+"/pitr", map[string]any{"days": n}, "point-in-time recovery")
	})
	return waits(c)
}

// pitrBackups prints an instance's point-in-time recovery health: the range
// it can restore, the last base backup, the WAL archive.
func (a *app) pitrBackups() *cobra.Command {
	return leaf("status <tile>", "operated.pitr-status", "(postgres) Show point-in-time recovery health", exact(1),
		a.at(atTile, func(_ *cobra.Command, p string, _ []string) error {
			v, err := a.call(GET, p+"/pitr", nil)
			if err != nil {
				return err
			}
			if a.json {
				return a.show(v)
			}
			m, _ := v.(map[string]any)
			if m["on"] != true {
				a.say("Point-in-time restore is off. Turn it on: stkr operated pitr set %s --days 7", last(p))
				return nil
			}
			at := func(k string) string { return a.stamp(cell(m[k]), stampLayout) }
			rs, _ := m["restorable_ranges"].([]any)
			switch {
			case len(rs) > 1:
				for _, r := range rs {
					r, _ := r.(map[string]any)
					a.say("Restorable from %s to %s", a.stamp(cell(r["from"]), stampLayout), a.stamp(cell(r["to"]), stampLayout))
				}
				a.say("A failover lost WAL between the ranges; a restore into the gap is refused.")
			case m["restorable_from"] == nil:
				a.say("Restorable: not yet (no base backup is finished and shipped)")
			case m["restorable_to"] == nil:
				a.say("Restorable from %s (the archive has not reported yet)", at("restorable_from"))
			default:
				a.say("Restorable from %s to %s", at("restorable_from"), at("restorable_to"))
			}
			if b, _ := m["last_base"].(map[string]any); b != nil {
				switch {
				case b["active"] == true:
					a.say("Last base backup: running")
				case b["ok"] == true:
					a.say("Last base backup: ok, %s", a.stamp(cell(b["at"]), stampLayout))
				default:
					a.say("Last base backup: failed, %s: %s", a.stamp(cell(b["at"]), stampLayout), cell(b["error"]))
				}
			} else {
				a.say("Last base backup: none yet")
			}
			a.say("WAL archive: %s on %s; %s waiting on the box",
				plural(int(num(m["wal_bundles"])), "bundle", "bundles")+", "+gb(m["wal_bytes"]),
				cell(m["dest"]), plural(int(num(m["segments_waiting"])), "segment", "segments"))
			if m["local"] == true {
				a.say("The archive is on this server's disk: it protects against a bad migration, not a lost server.")
			}
			if e := cell(m["error"]); e != "(none)" {
				a.say("Last error: %s", e)
			}
			return nil
		}))
}

// tileRestore restores a postgres instance to a time into a new instance
// tile next to it and keeps it for a look; accept-restore makes it the
// instance.
func (a *app) tileRestore() *cobra.Command {
	var at string
	c := waits(leaf(
		"restore <tile>",
		"operated.restore",
		"(postgres) Restore an instance to a time into a new instance <tile>-restored-YYYYMMDD-HHMM; the source is not touched. Slices restore with `slice restore`, backups with `backup restore`",
		exact(1),
		nil,
	))
	c.Flags().StringVar(&at, "at", "", "the time: RFC3339 with an offset (2026-11-07T10:42:00+01:00, or Z), or latest")
	_ = c.MarkFlagRequired("at")
	c.Example = "  stkr operated restore pg --at 2026-11-07T10:42:00Z\n  stkr operated restore pg --at latest"
	c.RunE = a.at(atTile, func(c *cobra.Command, p string, _ []string) error {
		v, err := a.call(POST, p+"/restore", map[string]string{"at": at})
		if err != nil {
			return err
		}
		m, _ := v.(map[string]any)
		t, _ := m["tile"].(map[string]any)
		a.say("created %s; restoring %s to %s. Accept it with: stkr operated accept-restore %s", cell(t["slug"]), last(p), at, cell(t["slug"]))
		if nw, _ := c.Flags().GetBool("no-wait"); nw {
			return a.show(m["job"], "id", "kind", "state")
		}
		base, err := a.orgPath()
		if err != nil {
			return err
		}
		return a.follow(base, m["job"], "restore")
	})
	return c
}

// tileAcceptRestore swaps a restored copy's data under its source instance.
func (a *app) tileAcceptRestore() *cobra.Command {
	c := waits(leaf(
		"accept-restore <tile>",
		"operated.accept-restore",
		"(postgres) Make a restored copy the instance it was restored from; the source's apps keep their address and credentials",
		exact(1),
		nil,
	))
	c.RunE = a.at(atTile, func(c *cobra.Command, p string, _ []string) error {
		if err := a.confirm("Replace the data of the instance " + last(p) + " was restored from with this copy? The old data stays as an orphaned volume until retention ends."); err != nil {
			return err
		}
		return a.orgJob(c, POST, p+"/accept-restore", nil, "promote")
	})
	return c
}

// operatedOf is the instance row of the operated tile at p, read from its
// env's operated list.
func (a *app) operatedOf(c *cobra.Command, p string) (map[string]any, error) {
	v, err := a.call(GET, p, nil)
	if err != nil {
		return nil, err
	}
	t, _ := v.(map[string]any)
	ep, err := a.path(c, atEnv, "")
	if err != nil {
		return nil, err
	}
	m, err := a.find(ep+"/operated", "operated tile", cell(t["id"]), "tile_id")
	if err != nil {
		return nil, fmt.Errorf("%s is not an operated tile with an instance", cell(t["slug"]))
	}
	return m, nil
}

// envPairs replaces an operated tile's env pairs after printing the diff and
// asking.
func (a *app) envPairs() *cobra.Command {
	var empty bool
	c := leaf(
		"env-pairs <tile> [consumer-env=env ...]",
		"tile.get,operated.list,operated.env-pairs",
		"Replace an operated tile's env pairs (a consumer's env name to one of this stack's envs); prints the diff, then asks",
		atLeast(1),
		nil,
	)
	c.Flags().BoolVar(&empty, "clear", false, "empty the map")
	c.RunE = a.at(atTile, func(c *cobra.Command, p string, args []string) error {
		pairs := map[string]string{}
		for _, s := range args[1:] {
			k, v, err := kv(s)
			if err != nil {
				return err
			}
			pairs[k] = v
		}
		switch {
		case empty && len(pairs) > 0:
			return usage("--clear takes no pairs")
		case !empty && len(pairs) == 0:
			return usage("give consumer-env=env pairs, or --clear")
		}
		m, err := a.operatedOf(c, p)
		if err != nil {
			return err
		}
		old, _ := m["env_pairs"].(map[string]any) // null when never set
		keys := slices.Collect(maps.Keys(pairs))
		for k := range old {
			if _, ok := pairs[k]; !ok {
				keys = append(keys, k)
			}
		}
		slices.Sort(keys)
		var rows [][]string
		for _, k := range keys {
			was, now := "", pairs[k]
			if x, ok := old[k]; ok {
				was = cell(x)
			}
			if was != now {
				rows = append(rows, []string{k, cell(was), cell(now)})
			}
		}
		if !a.json {
			a.table([]string{"consumer env", "old", "new"}, rows)
		}
		if err := a.confirm("Replace the env pairs of " + last(p) + "?"); err != nil {
			return err
		}
		v, err := a.call(PUT, p+"/env-pairs", map[string]any{"env_pairs": pairs})
		if err != nil {
			return err
		}
		return a.show(v, operatedCols...)
	})
	return c
}

// sliceAccess sets a consumer's access to one slice tile of its env; --rm
// drops the entry, so the slice's default applies.
func (a *app) sliceAccess() *cobra.Command {
	var sl, access string
	var rm bool
	c := leaf(
		"access [tile]",
		"slice.access",
		"Set the tile's access to a slice tile of its env; a bound tile is re-granted in place",
		upTo(1),
		a.at(atTile, func(_ *cobra.Command, p string, _ []string) error {
			want := access
			switch {
			case rm && access != "":
				return usage("give --access or --rm, not both")
			case rm:
				want = "default"
			case access == "":
				return usage("give --access read|write, or --rm")
			}
			v, err := a.call(PUT, p+"/slice-access", map[string]string{
				"slice":  sl,
				"access": want,
			})
			if err != nil {
				return err
			}
			return a.show(v, "slug", "slice_access")
		}),
	)
	c.Flags().StringVar(&sl, "slice", "", "the slice tile's slug")
	c.Flags().StringVar(&access, "access", "", "read or write")
	c.Flags().BoolVar(&rm, "rm", false, "drop the entry: the slice's default access applies")
	_ = c.MarkFlagRequired("slice")
	return c
}

// sliceTiles is the slice noun: a database or bucket cut from an operated
// tile, bound by the tiles of its env that ref it or name it in slice_access.
func (a *app) sliceTiles() *cobra.Command {
	var from, access string
	var exts []string
	add := leaf(
		"add <slug>",
		"slice.create",
		"Make a slice tile in --env, cut from --from at its deploy",
		exact(1),
		a.at(atEnv, func(_ *cobra.Command, p string, args []string) error {
			body := map[string]any{
				"name":           args[0],
				"provision_from": from,
				"default_access": access,
			}
			if len(exts) > 0 {
				body["extensions"] = exts
			}
			v, err := a.call(POST, p+"/slices", body)
			if err != nil {
				return err
			}
			return a.show(v, sliceCols...)
		}),
	)
	add.Flags().StringVar(&from, "from", "", "the operated tile, <stack>:<env>:<tile>")
	add.Flags().StringVar(&access, "access", "", "the default access of its consumers, read or write (default write)")
	add.Flags().StringSliceVar(&exts, "extensions", nil, "postgres extensions of the slice's database, comma separated")
	_ = add.MarkFlagRequired("from")
	return scoped(noun("slice", "Slice tiles: a database or bucket cut from an operated tile",
		add,
		a.get("get [slice]", "slice.get", "Show a slice tile and the instance it resolves to", atTile, "/slice"),
		a.get(
			"bindings [slice]",
			"slice.bindings",
			"List the tiles holding a cred on the slice",
			atTile,
			"/bindings",
			"consumer",
			"kind",
			"access",
			"user",
			"since",
			"state?",
			"reason?",
		),
		a.sliceBranch(),
		a.sliceExtensions(),
		a.sliceForward(),
		a.sliceBucket(),
		a.get("usage [slice]", "slice.usage", "Show a bucket's current bytes and its old versions' bytes, apart", atTile,
			"/bucket-usage", "current_bytes", "old_bytes"),
		a.sliceRestore(),
		leaf(
			"on-remove <slice> <keep|drop>",
			"slice.on-remove",
			"Keep or drop the data when the slice tile is removed",
			exact(2),
			a.at(atTile, func(_ *cobra.Command, p string, args []string) error {
				if args[1] == "drop" {
					if err := a.confirm("Drop " + last(p) + "'s data when the slice tile is removed?"); err != nil {
						return err
					}
				}
				v, err := a.call(PUT, p+"/on-remove", map[string]string{"on_remove": args[1]})
				if err != nil {
					return err
				}
				return a.show(v, sliceCols...)
			}),
		),
		leaf(
			"url <slice> <direct|pooled>",
			"slice.url",
			"Choose whether a postgres slice's url, host and port point at the instance or its pooler",
			exact(2),
			a.at(atTile, func(_ *cobra.Command, p string, args []string) error {
				v, err := a.call(PUT, p+"/url", map[string]string{"url": args[1]})
				if err != nil {
					return err
				}
				return a.show(v, sliceCols...)
			}),
		),
	), true)
}

// sliceBucket sets a bucket slice's versioning, quota and CORS; only the
// flags given change.
func (a *app) sliceBucket() *cobra.Command {
	var days, quota int
	var cors []string
	c := leaf(
		"bucket <slice>",
		"slice.get,slice.bucket",
		"Set a bucket slice's version history, size cap and CORS origins",
		exact(1),
		nil,
	)
	c.RunE = a.at(atTile, func(c *cobra.Command, p string, _ []string) error {
		f := c.Flags()
		if !f.Changed("version-days") && !f.Changed("quota-gb") && !f.Changed("cors") {
			return usage("nothing to set; pass --version-days, --quota-gb or --cors")
		}
		v, err := a.call(GET, p+"/slice", nil)
		if err != nil {
			return err
		}
		cur, _ := v.(map[string]any)
		body := map[string]any{"version_days": cur["version_days"], "quota_gb": cur["quota_gb"], "cors_origins": cur["cors_origins"]}
		if f.Changed("version-days") {
			body["version_days"] = days
		}
		if f.Changed("quota-gb") {
			body["quota_gb"] = quota
		}
		if f.Changed("cors") {
			origins := []string{}
			for _, o := range cors {
				if o != "" {
					origins = append(origins, o)
				}
			}
			body["cors_origins"] = origins
		}
		if _, err := a.call(PUT, p+"/bucket", body); err != nil {
			return err
		}
		v, err = a.call(GET, p+"/slice", nil)
		if err != nil {
			return err
		}
		return a.show(v, "slug", "version_days", "quota_gb", "cors_origins")
	})
	c.Flags().IntVar(&days, "version-days", 7, "days old versions are kept; 0 turns versioning off")
	c.Flags().IntVar(&quota, "quota-gb", 0, "hard size cap in GB; 0 = none")
	c.Flags().StringSliceVar(&cors, "cors", nil, "origins CORS allows, e.g. https://app.example.com; \"\" clears them")
	return c
}

// sliceRestore queues the restore of a bucket to a past time and follows it.
func (a *app) sliceRestore() *cobra.Command {
	var at, prefix, key string
	c := waits(leaf(
		"restore <slice>",
		"slice.restore",
		"Copy a bucket's objects back as they were at --at, as new versions. Never deletes. Runs file by file, not atomically. Instances restore with `operated restore`, backups with `backup restore`",
		exact(1),
		nil,
	))
	c.RunE = a.at(atTile, func(c *cobra.Command, p string, _ []string) error {
		if _, err := time.Parse(time.RFC3339, at); err != nil {
			return usage("--at takes a time with an offset, like 2026-11-09T10:00:00Z")
		}
		if key != "" && prefix != "" {
			return usage("give --key or --prefix, not both")
		}
		what := "the whole bucket"
		switch {
		case key != "":
			what = key
		case prefix != "":
			what = prefix + "*"
		}
		if err := a.confirm("Restore " + what + " to " + at + "? Files are copied back one by one, not atomically; nothing is deleted."); err != nil {
			return err
		}
		return a.orgJob(c, POST, p+"/bucket-restore", map[string]string{"at": at, "prefix": prefix, "key": key}, "restore")
	})
	c.Flags().StringVar(&at, "at", "", "restore to how the objects were at this time (RFC3339 with an offset)")
	c.Flags().StringVar(&prefix, "prefix", "", "only keys under this prefix (default: the whole bucket)")
	c.Flags().StringVar(&key, "key", "", "only this one object")
	_ = c.MarkFlagRequired("at")
	return c
}

// sliceBranch copies a postgres slice as of now into a new slice tile and
// follows the job that loads it. --to-env, not --env: --env is the scope the
// source slice is in.
func (a *app) sliceBranch() *cobra.Command {
	var toEnv, instance, expires, at string
	c := waits(leaf(
		"branch <slice>",
		"slice.branch",
		"Copy a postgres slice as of now, or --at a past time, into a new slice tile <slice>-br-xxxx",
		exact(1),
		nil,
	))
	c.RunE = a.at(atTile, func(c *cobra.Command, p string, args []string) error {
		body := map[string]string{}
		for k, v := range map[string]string{"env": toEnv, "instance": instance, "expires": expires, "at": at} {
			if v != "" {
				body[k] = v
			}
		}
		v, err := a.call(POST, p+"/branch", body)
		if err != nil {
			return err
		}
		m, _ := v.(map[string]any)
		t, _ := m["tile"].(map[string]any)
		if at != "" {
			a.say("created %s; restoring the instance to %s in a scratch copy, then copying %s from it (takes a while)", cell(t["slug"]), at, args[0])
		} else {
			a.say("created %s; copying %s as of now (the dump runs against the live instance)", cell(t["slug"]), args[0])
		}
		if nw, _ := c.Flags().GetBool("no-wait"); nw {
			return a.show(m["job"], "id", "kind", "state")
		}
		base, err := a.orgPath()
		if err != nil {
			return err
		}
		return a.follow(base, m["job"], "copy")
	})
	c.Flags().StringVar(&toEnv, "to-env", "", "the env the branch goes to: an env of the stack, or <stack>:<env> (default: the source's)")
	c.Flags().StringVar(&instance, "instance", "", "the postgres tile it lives on: <stack>:<env>:<tile>, or a tile of --to-env (default: the source's)")
	c.Flags().StringVar(&expires, "expires", "", "delete the branch after this long, e.g. 3d or 36h (default: never)")
	c.Flags().StringVar(&at, "at", "", "copy it as of this time: RFC3339 with an offset, or latest (default: now; needs point-in-time recovery on)")
	return c
}

// sliceForward tunnels a local port to the postgres a slice lives on and
// prints a connection string with that slice's own owner credentials only.
func (a *app) sliceForward() *cobra.Command {
	var local int
	c := leaf(
		"forward <slice>",
		"slice.creds,slice.forward",
		"Tunnel a local port to the slice's postgres and print its connection string",
		exact(1),
		a.at(atTile, func(_ *cobra.Command, p string, _ []string) error {
			if a.json {
				return usage("forward has no machine-readable output; drop --json")
			}
			v, err := a.call(GET, p+"/slice-creds", nil)
			if err != nil {
				return err
			}
			m, _ := v.(map[string]any)
			if local == 0 {
				local = -1
			}
			return a.serveForward(p+"/slice-forward", url.Values{}, "127.0.0.1", local, tileName(p), func(port int) {
				u := url.URL{
					Scheme: "postgres",
					User:   url.UserPassword(cell(m["user"]), cell(m["password"])),
					Host:   net.JoinHostPort("127.0.0.1", strconv.Itoa(port)),
					Path:   "/" + cell(m["database"]),
				}
				a.say("%s", u.String())
			})
		}),
	)
	c.Flags().IntVarP(&local, "port", "p", 0, "the local port (default: a free one)")
	return c
}

func (a *app) operated() *cobra.Command {
	var engine, dump, slice string
	var major int
	create := waits(leaf("create <name>", "operated.create,operated.from-dump", "Make an operated tile (an engine, for example postgres or s3) in --env", exact(1), nil))
	keys := tileFlags(create)
	// ponytail: the flags stay accepted (changed() reads them); they are only hidden from help.
	for _, n := range []string{"git", "branch", "dockerfile", "context", "watch-paths", "build-args", "schedule", "trigger", "timeout", "command", "entrypoint", "files", "protocol", "health-http-path", "health-http-status", "health-http-interval", "health-http-timeout", "health-http-retries", "health-exec-cmd", "health-exec-interval", "health-exec-timeout", "health-exec-retries", "health-exec-start-period", "published-ports", "published-allow", "depends-on", "update-policy", "tag-policy"} {
		_ = create.Flags().MarkHidden(n)
	}
	create.Flags().StringVar(&engine, "engine", "", "the engine, for example postgres or s3")
	create.Flags().StringVar(&dump, "from-dump", "", "load a pg_dump (custom or plain SQL) into a new slice tile; - reads stdin")
	create.Flags().StringVar(&slice, "slice", "", "the slice tile the dump loads into (default <name>-db)")
	create.Flags().IntVar(&major, "major", 0, "postgres major, 14 to 18 (default: the newest still supported)")
	_ = create.MarkFlagRequired("engine")
	create.RunE = a.at(atEnv, func(c *cobra.Command, p string, args []string) error {
		body, err := changed(c, keys)
		if err != nil {
			return err
		}
		if dump != "" {
			if body != nil {
				return usage("--from-dump takes no tile flags; set them once the tile is made")
			}
			return a.operatedFromDump(c, p, args[0], engine, dump, slice, major)
		}
		if slice != "" {
			return usage("--slice goes with --from-dump")
		}
		if body == nil {
			body = map[string]any{}
		}
		body["name"], body["engine"] = args[0], engine
		if major != 0 {
			body["major"] = major
		}
		v, err := a.call(POST, p+"/operated", body)
		if err != nil {
			return err
		}
		a.fileHint(p)
		return a.show(v)
	})
	opr := noun("operated", "Operated tiles: engines stackr runs, for example postgres or s3",
		a.get("ls", "operated.list", "List the env's operated tiles", atEnv, "/operated", operatedCols...),
		create,
		a.allow(),
		a.envPairs(),
		noun("pitr", "(postgres) Point-in-time recovery", a.pitr(), a.pitrBackups()),
		a.tileRestore(),
		a.tileAcceptRestore(),
		a.operatedStandby(),
		a.operatedSync(),
		a.operatedStatus(),
		a.operatedSwitchover(),
		a.operatedFailover(),
	)
	opr.AddCommand(a.operatedSettings()...)
	opr.Aliases = []string{"opr"}
	return scoped(opr, false)
}

// operatedFromDump streams the dump (a file, or stdin for -) to the panel,
// which makes the tile and its slice and queues the load; the load's job is
// followed to its end, so a failed load exits non-zero with its error.
func (a *app) operatedFromDump(c *cobra.Command, envPath, name, engine, dump, slice string, major int) error {
	var in io.Reader = a.in
	if dump != "-" {
		f, err := os.Open(dump)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		in = f
	}
	q := url.Values{"name": {name}, "engine": {engine}}
	if slice != "" {
		q.Set("slice", slice)
	}
	if major != 0 {
		q.Set("major", strconv.Itoa(major))
	}
	v, err := a.call(POST, envPath+"/operated/from-dump?"+q.Encode(), in)
	if err != nil {
		return err
	}
	m, _ := v.(map[string]any)
	t, _ := m["tile"].(map[string]any)
	a.say("created %s; loading the dump", cell(t["slug"]))
	if nw, _ := c.Flags().GetBool("no-wait"); nw {
		return a.show(m["job"], "id", "kind", "state")
	}
	base, err := a.orgPath()
	if err != nil {
		return err
	}
	return a.follow(base, m["job"], "load")
}

// ---- params ----

// param splits "collection.NAME".
func param(s string) (string, string, error) {
	c, n, ok := strings.Cut(s, ".")
	if !ok || c == "" || n == "" {
		return "", "", usage("%q is not collection.NAME", s)
	}
	return c, n, nil
}

func (a *app) params() *cobra.Command {
	var reveal, secret, force bool
	var out, file string
	get := leaf("get [collection.NAME]", "org.params,env.params,tier.params,org-pr.params,stack-pr.params,admin.params,org.secrets,env.secrets,tier.secrets,org-pr.secrets,stack-pr.secrets,admin.secrets",
		"List params at the level; secrets stay masked unless --reveal", upTo(1), nil)
	get.RunE = func(c *cobra.Command, args []string) error {
		p, err := a.paramsPath(c)
		if err != nil {
			return err
		}
		sub := "/params"
		if reveal {
			sub += "/secrets"
		}
		v, err := a.call(GET, p+sub, nil)
		if err != nil {
			return err
		}
		xs, _ := v.([]any)
		for _, x := range xs {
			if m, _ := x.(map[string]any); !reveal && !a.json && m["kind"] == "secret" {
				m["value"] = "****"
			}
		}
		if len(args) == 1 {
			col, name, err := param(args[0])
			if err != nil {
				return err
			}
			for _, x := range xs {
				m, _ := x.(map[string]any)
				if m["collection"] == col && m["name"] == name {
					return a.show(m, paramCols...)
				}
			}
			return noParam(args[0], xs)
		}
		return a.show(v, paramCols...)
	}
	get.Flags().BoolVar(&reveal, "reveal", false, "show secret values (needs write access; logged)")
	var gen bool
	var length int
	send := func(c *cobra.Command, lines []string) error {
		p, err := a.paramsPath(c)
		if err != nil {
			return err
		}
		if gen {
			if len(lines) == 0 {
				return usage("--generate takes collection.NAME, no value")
			}
			if length < 16 || length > 128 {
				return usage("--length is 16 to 128")
			}
			secret = true
			for i, l := range lines {
				if strings.Contains(l, "=") {
					return usage("--generate takes collection.NAME, no value")
				}
				lines[i] = l + "=" + genSecret(length)
			}
		}
		kind := "param"
		if secret {
			kind = "secret"
		}
		body := make([]map[string]string, 0, len(lines))
		for _, l := range lines {
			k, v, err := kv(l)
			if err != nil {
				return err
			}
			col, name, err := param(k)
			if err != nil {
				return err
			}
			body = append(body, map[string]string{
				"collection": col,
				"name":       name,
				"kind":       kind,
				"value":      v,
			})
		}
		if len(body) == 0 {
			return usage("nothing to set")
		}
		v, err := a.call(PATCH, p+"/params", body)
		if err != nil {
			return err
		}
		return a.redeploying(c, v)
	}
	set := leaf("set <collection.NAME[=value]>...", "org.params-set,env.params-set,tier.params-set,org-pr.params-set,stack-pr.params-set,admin.params-set",
		"Set params; others at the level stay", atLeast(1),
		func(c *cobra.Command, args []string) error { return send(c, args) })
	set.Example = "  stkr params set app.mode=prod --env dev\n  stkr params set app.token=s3cret --secret --env dev"
	merge := leaf("merge", "org.params-set,env.params-set,tier.params-set,org-pr.params-set,stack-pr.params-set,admin.params-set",
		"Set every collection.NAME=value line of a file (-f, \"-\" stdin); others stay", exact(0),
		func(c *cobra.Command, _ []string) error {
			b, err := readFile(a, file)
			if err != nil {
				return err
			}
			var lines []string
			sc := bufio.NewScanner(strings.NewReader(string(b)))
			for sc.Scan() {
				if l := strings.TrimSpace(sc.Text()); l != "" && !strings.HasPrefix(l, "#") {
					lines = append(lines, l)
				}
			}
			return send(c, lines)
		})
	merge.Flags().StringVarP(&file, "file", "f", "-", "the file (\"-\" for stdin)")
	for _, c := range []*cobra.Command{set, merge} {
		c.Flags().BoolVar(&secret, "secret", false, "store the values as secrets")
		waitFlag(c)
	}
	set.Flags().BoolVar(&gen, "generate", false, "set each NAME to a fresh random secret (no =value)")
	set.Flags().IntVar(&length, "length", 32, "length of a generated secret, 16 to 128")
	export := leaf("export", "org.secrets,env.secrets,tier.secrets,org-pr.secrets,stack-pr.secrets,admin.secrets",
		"Write every param, secrets included, as collection.NAME=value; the one command that puts secrets on disk", exact(0),
		func(c *cobra.Command, _ []string) error {
			p, err := a.paramsPath(c)
			if err != nil {
				return err
			}
			v, err := a.call(GET, p+"/params/secrets", nil)
			if err != nil {
				return err
			}
			if a.json {
				return a.show(v)
			}
			var sb strings.Builder
			xs, _ := v.([]any)
			for _, x := range xs {
				m, _ := x.(map[string]any)
				fmt.Fprintf(&sb, "%s.%s=%s\n", m["collection"], m["name"], m["value"])
			}
			if out == "" || out == "-" {
				_, err = io.WriteString(a.out, sb.String())
				return err
			}
			mode := os.O_WRONLY | os.O_CREATE | os.O_EXCL
			if force {
				mode = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
			}
			f, err := os.OpenFile(out, mode, 0o600)
			if errors.Is(err, os.ErrExist) {
				return fmt.Errorf("%s exists; --force overwrites it", out)
			}
			if err != nil {
				return err
			}
			if _, err := f.WriteString(sb.String()); err != nil {
				_ = f.Close()
				return err
			}
			return f.Close()
		})
	export.Flags().StringVarP(&out, "output", "o", "", "the file (0600; default stdout)")
	export.Flags().BoolVar(&force, "force", false, "overwrite an existing file")
	return levelFlag(noun("params", "The param store: org and env levels, a tier's (--tier), the PR blocks (--pr), and the server's own (--level server, admin only)",
		get,
		set,
		merge,
		a.paramsImport(),
		export,
		waitFlag(leaf(
			"rm <collection.NAME>",
			"org.param-delete,env.param-delete,tier.param-delete,org-pr.param-delete,stack-pr.param-delete,admin.param-delete",
			"Delete a param at the level",
			exact(1),
			func(c *cobra.Command, args []string) error {
				p, err := a.paramsPath(c)
				if err != nil {
					return err
				}
				col, name, err := param(args[0])
				if err != nil {
					return err
				}
				have, err := a.call(GET, p+"/params", nil)
				if err != nil {
					return err
				}
				xs, _ := have.([]any)
				if !hasParam(xs, col, name) {
					return noParam(args[0], xs)
				}
				warn := "Tiles that read it fail their next deploy until it is set again."
				if flag(c, "level") == "server" {
					warn = "Server file items that read it are blocked until it is set again."
				}
				if err := a.confirm("Delete param " + args[0] + "? " + warn); err != nil {
					return err
				}
				v, err := a.call(DELETE, p+"/params/"+url.PathEscape(col)+"/"+url.PathEscape(name), nil)
				if err != nil {
					return err
				}
				return a.redeploying(c, v)
			},
		)),
	), true)
}

// envLock locks or unlocks an off-tier env; a tiered env takes its tier's.
func (a *app) envLock(locked bool) *cobra.Command {
	use, short := "unlock", "Unlock the environment: other envs may read its params"
	if locked {
		use, short = "lock", "Lock the environment: other envs cannot read its params"
	}
	return leaf(use, "env.update", short, exact(0), a.at(atEnv, func(_ *cobra.Command, p string, _ []string) error {
		_, err := a.call(PATCH, p, map[string]bool{"locked": locked})
		return err
	}))
}

// waitFlag gives a change that redeploys --wait.
func waitFlag(c *cobra.Command) *cobra.Command {
	c.Flags().Bool("wait", false, "follow the redeploys to their end; exit 1 if one fails")
	return c
}

// redeploying reports the jobs a change started ({tile, env, job} rows): a
// line per tile, the rows themselves under --json, and with --wait each job
// followed to its end (the first failure is the error).
func (a *app) redeploying(c *cobra.Command, v any) error {
	rs, _ := v.([]any)
	wait, _ := c.Flags().GetBool("wait")
	for _, r := range rs {
		m, _ := r.(map[string]any)
		if !wait {
			_, _ = fmt.Fprintf(a.errw, "redeploying %s (%s): stkr job log %s --follow\n",
				cell(m["tile"]), cell(m["env"]), cell(m["job"]))
		}
	}
	if a.json && len(rs) > 0 {
		if err := a.show(v); err != nil {
			return err
		}
	}
	if !wait || len(rs) == 0 {
		return nil
	}
	base, err := a.orgPath()
	if err != nil {
		return err
	}
	var first error
	for _, r := range rs {
		m, _ := r.(map[string]any)
		err := a.follow(base, map[string]any{"id": cell(m["job"])}, "redeploy of "+cell(m["tile"]))
		if first == nil {
			first = err
		}
	}
	return first
}

// paramNames is collection.NAME for each param in the level's list.
func paramNames(xs []any) []string {
	out := make([]string, 0, len(xs))
	for _, x := range xs {
		m, _ := x.(map[string]any)
		out = append(out, cell(m["collection"])+"."+cell(m["name"]))
	}
	return out
}

func hasParam(xs []any, col, name string) bool {
	return slices.Contains(paramNames(xs), col+"."+name)
}

// noParam is the unknown-param error, with the closest name if one is near.
func noParam(want string, xs []any) error {
	if s := closest(want, paramNames(xs)); s != "" {
		return fmt.Errorf("no param %s at this level; did you mean %s?", want, s)
	}
	return fmt.Errorf("no param %s at this level", want)
}

func readFile(a *app, name string) ([]byte, error) {
	if name == "-" {
		return io.ReadAll(a.in)
	}
	if name == "" {
		return nil, nil
	}
	return os.ReadFile(name)
}

// ---- volumes and backups ----

func (a *app) volumes() *cobra.Command {
	add := leaf(
		"add <slug>",
		"org.volume-declare,stack.volume-declare,env.volume-declare",
		"Declare a volume at the level",
		exact(1),
		func(c *cobra.Command, args []string) error {
			p, err := a.levelPath(c)
			if err != nil {
				return err
			}
			v, err := a.call(POST, p+"/volumes", map[string]any{"slug": args[0]})
			if err != nil {
				return err
			}
			return a.show(v, volumeCols...)
		},
	)
	return levelFlag(noun("volume", "Volumes",
		leaf("ls", "org.volumes,stack.volumes,env.volumes", "List volumes at the level", exact(0),
			func(c *cobra.Command, _ []string) error {
				p, err := a.levelPath(c)
				if err != nil {
					return err
				}
				v, err := a.call(GET, p+"/volumes", nil)
				if err != nil {
					return err
				}
				return a.show(v, volumeCols...)
			}),
		add,
		a.volumeMoveToDisk(),
		a.volumeCap(),
		a.volumeDiscard(),
		a.volumeRm(),
		a.volumeWipe(),
		a.volumeRestore(),
	), false)
}

func (a *app) volumeRm() *cobra.Command {
	var backupFirst bool
	c := waits(leaf("rm <volume>", "org.volumes,stack.volumes,env.volumes,volume.delete,volume.delete-backed",
		"Delete a volume and its data now; --backup-first backs it up before it goes", exact(1),
		a.at(atOrg, func(c *cobra.Command, p string, args []string) error {
			id, name, err := a.volume(c, args[0])
			if err != nil {
				return err
			}
			if err := a.confirm("Delete volume " + name + " and its data now? Backups already taken are kept."); err != nil {
				return err
			}
			if backupFirst {
				return a.job(c, p, POST, p+"/volumes/"+id+"/delete", nil, "volume delete")
			}
			_, err = a.call(DELETE, p+"/volumes/"+id, nil)
			return err
		})))
	c.Flags().BoolVar(&backupFirst, "backup-first", false, "back the volume up first; nothing is deleted if the backup fails")
	return c
}

func (a *app) volumeWipe() *cobra.Command {
	var stop, backupFirst bool
	c := waits(leaf("wipe <volume>", "volume.wipe",
		"Empty a volume's contents; the volume, its cap and its schedules stay", exact(1),
		a.at(atOrg, func(c *cobra.Command, p string, args []string) error {
			id, name, err := a.volume(c, args[0])
			if err != nil {
				return err
			}
			if err := a.confirm("Wipe all data in volume " + name + "? The volume itself stays."); err != nil {
				return err
			}
			return a.job(c, p, POST, p+"/volumes/"+id+"/wipe",
				map[string]bool{"stop_tiles": stop, "backup_first": backupFirst}, "volume wipe")
		})))
	c.Flags().BoolVar(&stop, "stop-tiles", false, "stop the tiles that mount it for the wipe, then start them again")
	c.Flags().BoolVar(&backupFirst, "backup-first", false, "back the volume up first; nothing is wiped if the backup fails")
	return c
}

func (a *app) volumeRestore() *cobra.Command {
	return leaf("restore <volume>", "volume.restore", "Take an orphaned volume (one a stack file dropped) back", exact(1),
		a.at(atOrg, func(c *cobra.Command, p string, args []string) error {
			id, _, err := a.volume(c, args[0])
			if err != nil {
				return err
			}
			_, err = a.call(POST, p+"/volumes/"+id+"/restore-orphan", nil)
			return err
		}))
}

// volume finds a volume by id or slug at the linked env, stack and org, in
// that order, for the name a confirmation shows.
// ponytail: one outside the linked levels goes by the id as given, and the
// server 404s a wrong one.
func (a *app) volume(c *cobra.Command, ref string) (id, name string, err error) {
	for _, lv := range []level{atEnv, atStack, atOrg} {
		p, err := a.path(c, lv, "")
		if err != nil {
			continue
		}
		v, err := a.find(p+"/volumes", "volume", ref, "id", "slug")
		var e *apiErr
		switch {
		case err == nil:
			return cell(v["id"]), cell(v["slug"]) + " (" + cell(v["scope_kind"]) + ")", nil
		case errors.As(err, &e), errors.Is(err, errAmbiguous):
			return "", "", err
		}
	}
	return ref, ref, nil
}

func (a *app) backups() *cobra.Command {
	org := func(f func(c *cobra.Command, p string, args []string) error) func(*cobra.Command, []string) error {
		return a.at(atOrg, f)
	}
	list := func(use, op, short, sub string, cols ...string) *cobra.Command {
		return leaf(use, op, short, exact(1), org(func(_ *cobra.Command, p string, args []string) error {
			v, err := a.call(GET, p+"/volumes/"+args[0]+sub, nil)
			if err != nil {
				return err
			}
			return a.show(v, cols...)
		}))
	}
	schedKeys := func(c *cobra.Command) map[string]string {
		c.Flags().String("method", "", "the backup method (stkr backup methods lists them)")
		c.Flags().String("dest", "", "the destination id (default: local)")
		c.Flags().String("schedule", "", "a cron expression")
		c.Flags().String("tz", "UTC", "the cron's timezone")
		c.Flags().Int("keep", 7, "archives to keep (0: all)")
		c.Flags().String("mode", "", "the method's mode")
		return map[string]string{
			"method":   "method",
			"dest":     "dest_id",
			"schedule": "cron",
			"tz":       "timezone",
			"keep":     "keep",
			"mode":     "mode",
		}
	}
	create := leaf("create <volume-id>", "schedule.create", "Schedule backups of a volume", exact(1), nil)
	createKeys := schedKeys(create)
	create.RunE = org(func(c *cobra.Command, p string, args []string) error {
		body := map[string]any{
			"method":   flag(c, "method"),
			"cron":     flag(c, "schedule"),
			"timezone": flag(c, "tz"),
			"mode":     flag(c, "mode"),
		}
		body["keep"], _ = c.Flags().GetInt("keep")
		ch, err := changed(c, createKeys)
		if err != nil {
			return err
		}
		for k, v := range ch {
			body[k] = v
		}
		v, err := a.call(POST, p+"/volumes/"+args[0]+"/schedules", body)
		if err != nil {
			return err
		}
		return a.show(v, schedCols...)
	})
	set := leaf(
		"set <volume-id> <schedule-id>",
		"schedule.list,schedule.update",
		"Change a backup schedule; only the flags given change",
		exact(2),
		nil,
	)
	setKeys := schedKeys(set)
	set.RunE = org(func(c *cobra.Command, p string, args []string) error {
		ch, err := changed(c, setKeys)
		if err != nil || ch == nil {
			if err == nil {
				err = usage("nothing to set; pass a flag (stkr backup set --help)")
			}
			return err
		}
		cur, err := a.find(p+"/volumes/"+args[0]+"/schedules", "schedule", args[1], "id")
		if err != nil {
			return err
		}
		body := map[string]any{
			"method":   cur["method"],
			"dest_id":  cur["dest_id"],
			"cron":     cur["cron"],
			"timezone": cur["timezone"],
			"keep":     cur["keep"],
			"mode":     cur["mode"],
		}
		for k, v := range ch {
			body[k] = v
		}
		v, err := a.call(PUT, p+"/schedules/"+args[1], body)
		if err != nil {
			return err
		}
		return a.show(v, schedCols...)
	})
	var dest, method, mode, runID, target string
	now := waits(leaf("run <volume-id>", "backup.now", "Back a volume up now", exact(1),
		org(func(c *cobra.Command, p string, args []string) error {
			return a.orgJob(
				c,
				POST,
				p+"/volumes/"+args[0]+"/backups",
				map[string]string{"dest_id": dest, "method": method, "mode": mode},
				"backup",
			)
		})))
	now.Flags().StringVar(&dest, "dest", "", "the destination id (default: local)")
	now.Flags().StringVar(&method, "method", "", "the backup method")
	now.Flags().StringVar(&mode, "mode", "", "the method's mode")
	restore := waits(leaf("restore <volume-id>", "backup.restore", "Restore a backup run over a volume. Instances restore with `operated restore`, slices with `slice restore`", exact(1),
		org(func(c *cobra.Command, p string, args []string) error {
			if runID == "" {
				return usage("--run is required; stkr backup runs <volume-id> lists them")
			}
			if target == "" {
				target = args[0]
			}
			if err := a.confirm("Restore run " + runID + " over volume " + target + "'s live data? This cannot be undone."); err != nil {
				return err
			}
			return a.orgJob(
				c,
				POST,
				p+"/volumes/"+args[0]+"/restore",
				map[string]string{"run_id": runID, "target_volume_id": target},
				"restore",
			)
		})))
	restore.Flags().StringVar(&runID, "run", "", "the backup run to restore (required)")
	restore.Flags().StringVar(&target, "target", "", "restore into this volume instead (default: the source)")
	return noun("backup", "Volume backups",
		list("methods <volume-id>", "backup.methods", "List the ways a volume can be backed up", "/methods"),
		list("ls <volume-id>", "schedule.list", "List a volume's backup schedules", "/schedules", schedCols...),
		create,
		set,
		leaf("rm <schedule-id>", "schedule.delete", "Delete a backup schedule", exact(1),
			org(func(_ *cobra.Command, p string, args []string) error {
				if err := a.confirm("Remove backup schedule " + args[0] + "? Archives already in the bucket are kept."); err != nil {
					return err
				}
				_, err := a.call(DELETE, p+"/schedules/"+args[0], nil)
				return err
			})),
		list("runs <volume-id>", "backup.list", "List a volume's backup runs", "/runs", runCols...),
		now,
		restore,
	)
}

// last is the final segment of a path: the name a confirmation shows.
func last(p string) string {
	s, _ := url.PathUnescape(p[strings.LastIndex(p, "/")+1:])
	return s
}

// rate spells bytes per second the way the canvas's lane label does.
func rate(bps float64) string {
	switch {
	case bps >= 1<<20:
		return fmt.Sprintf("%.1f MB/s", bps/(1<<20))
	case bps >= 1<<10:
		return fmt.Sprintf("%.1f KB/s", bps/(1<<10))
	}
	return fmt.Sprintf("%.0f B/s", bps)
}

// genSecret is a random alphanumeric secret of n characters. The server's
// params.Generate is internal to the service, which the CLI never imports.
func genSecret(n int) string {
	var b strings.Builder
	for b.Len() < n {
		b.WriteString(rand.Text())
	}
	return b.String()[:n]
}

// releaseLs lists the stack's releases with their state and source; --env
// reads them as that env sees them (what waits for it, what it can roll
// back to).
func (a *app) releaseLs() *cobra.Command {
	return leaf("ls", "release.list", "List releases, newest first, with state and source", upTo(0),
		a.at(atStack, func(c *cobra.Command, p string, _ []string) error {
			sub := "/releases"
			if env := flag(c, "env"); env != "" {
				sub += "?env=" + url.QueryEscape(env)
			}
			v, err := a.call(GET, p+sub, nil)
			if err != nil {
				return err
			}
			return a.show(v, releaseCols...)
		}))
}

// waitQuery is the domain add and remove default: the call returns after the
// proxy update, with its error.
func waitQuery(noWait bool) string {
	if noWait {
		return ""
	}
	return "?wait=true"
}
