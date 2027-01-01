package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"golang.org/x/term"

	"github.com/FyrmForge/stackr/internal/cliconfig"
	"github.com/FyrmForge/stackr/internal/panelmaint"
)

// app is the runtime every command reads: where to talk, how to print,
// whether it may ask.
type app struct {
	json, yes        bool
	utc              bool // --utc: times in UTC, not this machine's zone
	tty              bool // stdin and stdout are a terminal: prompts and borders
	in               *bufio.Reader
	out, errw        io.Writer
	cfgPath          string
	cfg              config // the selected profile is current here
	base             config // the file as loaded: its current profile, whatever --profile picked
	profile          string // --profile
	client           *http.Client
	localMaintenance bool
	ctx              context.Context
	orgSlug          string // --org on a placement command: beats STACKR_ORG and the config
	noEnv            bool   // login: its own arguments, not STACKR_*, say where and as whom
	ver              string // this build's version, for the server-differs warning
	warnOnce         sync.Once
	planShown        bool // a plan was printed as a table: a job's own "plan:" log lines repeat it
}

type (
	config = cliconfig.Config
	link   = cliconfig.Link
)

func configPath() string {
	if p := os.Getenv("STACKR_CONFIG"); p != "" {
		return p
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = "."
	}
	return filepath.Join(dir, "stackr", "config.json")
}

// env is STACKR_<name> when set (and not logging in): CI authenticates with
// it and nothing is written to disk.
func (a *app) env(name, cfg string) string {
	if v := os.Getenv("STACKR_" + name); v != "" && !a.noEnv {
		return v
	}
	return cfg
}

func (a *app) server() string {
	if a.localMaintenance {
		return panelmaint.Origin
	}
	return a.env("SERVER", a.cfg.Server)
}

func (a *app) load() error {
	b, err := os.ReadFile(a.cfgPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, &a.cfg); err != nil {
		return fmt.Errorf("%s is corrupt (%w); delete it, or stkr login replaces it", a.cfgPath, err)
	}
	a.base = a.cfg
	return nil
}

// save writes the config with the file's own current profile current, so
// --profile never moves it; only stkr profile use does.
func (a *app) save() error {
	out := a.cfg
	if out.Name() != a.base.Name() {
		out, _ = out.Use(a.base.Name(), true)
	}
	return cliconfig.Save(a.cfgPath, out)
}

// here is the link of this directory or the nearest parent that has one.
func (a *app) here() (string, link) {
	dir, err := os.Getwd()
	if err != nil {
		return "", link{}
	}
	for d := dir; ; d = filepath.Dir(d) {
		if l, ok := a.cfg.Links[d]; ok {
			return d, l
		}
		if filepath.Dir(d) == d {
			return dir, link{}
		}
	}
}

// ---- errors and exit codes ----

// usageErr exits 2: the command line was wrong, not the request.
type usageErr struct{ msg string }

func (e usageErr) Error() string {
	return e.msg
}

func usage(format string, a ...any) error {
	return usageErr{fmt.Sprintf(format, a...)}
}

// apiErr is the API's typed refusal, printed as the server wrote it.
type apiErr struct {
	Msg    string `json:"error"`
	Status int    `json:"status"`
	Field  string `json:"field,omitempty"` // the request key a 400 names
	// Code, Flips and Moves are a 409 that lists what a change flips between
	// public and private and which envs it moves: send it again with
	// "confirm" set to Code (see callAsk).
	Code  string    `json:"code,omitempty"`
	Flips []askFlip `json:"flips,omitempty"`
	Moves []askMove `json:"moves,omitempty"`

	location string
}

type askFlip struct {
	Host      string `json:"host"`
	ToPrivate bool   `json:"to_private"`
}

type askMove struct {
	Placement string `json:"placement"`
	From      string `json:"from"`
	To        string `json:"to"`
}

// lines is the list of a 409 ask, the addresses that become public first.
func (e *apiErr) lines() []string {
	var out []string
	for _, f := range e.Flips {
		if !f.ToPrivate {
			out = append(out, f.Host+" becomes public")
		}
	}
	for _, f := range e.Flips {
		if f.ToPrivate {
			out = append(out, f.Host+" becomes private")
		}
	}
	for _, m := range e.Moves {
		out = append(out, m.Placement+" moves from "+m.From+" to "+m.To)
	}
	return out
}

func (e *apiErr) Error() string { return e.Msg }

// newClient dials in 10s and waits 5m for headers (a verb that checks before it answers); no overall timeout, so
// log and job streams run as long as the server keeps them open.
func newClient() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DialContext = (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	t.ResponseHeaderTimeout = 5 * time.Minute
	return &http.Client{Transport: t}
}

// fieldFlags maps an API field name to the flag that sets it: tile fields
// by the flag map in stack.go, limits.* by hand.
var fieldFlags = sync.OnceValue(func() map[string]string {
	m := map[string]string{"limits.memory_mb": "memory", "limits.cpu": "cpus"}
	for flag, field := range tileFlags(&cobra.Command{}) {
		m[field] = flag
	}
	return m
})

// flagMsg words a 400 about field for the command line: the flag that sets
// the field leads the message, and a positional argument's field name
// (name, slug) is dropped.
func flagMsg(field, msg string) string {
	rest, ok := strings.CutPrefix(msg, field+": ")
	if field == "" || !ok {
		return msg
	}
	if f := fieldFlags()[field]; f != "" {
		return "--" + f + ": " + rest
	}
	if field == "name" || field == "slug" {
		return rest
	}
	return msg
}

// settingsPath is a defaults rung write (`--set knob=value`), whose errors
// already name the knob the user typed.
func settingsPath(path string) bool {
	return strings.HasSuffix(path, "/settings") || strings.HasSuffix(path, "/admin/defaults")
}

// notFound words a 404 by what was asked for: the last name/kind pair of
// the request path, inside the names above it ("no tile "x" in shop/dev").
func notFound(path string) string {
	segs := strings.Split(strings.Trim(strings.SplitN(path, "?", 2)[0], "/"), "/")
	if len(segs) >= 2 && segs[0] == "orgs" { // the org is the caller's own
		segs = segs[2:]
	} else if segs[0] == "me" || segs[0] == "admin" { // a scope, not a kind
		segs = segs[1:]
	}
	if len(segs)%2 == 1 {
		segs = segs[:len(segs)-1]
	}
	if len(segs) < 2 {
		return "not found: " + path
	}
	un := func(s string) string {
		v, err := url.PathUnescape(s)
		if err != nil {
			return s
		}
		return v
	}
	var in []string
	for i := 1; i < len(segs)-2; i += 2 {
		in = append(in, un(segs[i]))
	}
	kind := strings.TrimSuffix(segs[len(segs)-2], "s")
	if kind == "sync-plan" { // the name is the env synced from, inside the stack
		kind, in = "env", in[:len(in)-1]
	}
	msg := fmt.Sprintf("no %s %q", kind, un(segs[len(segs)-1]))
	if len(in) > 0 {
		msg += " in " + strings.Join(in, "/")
	}
	return msg
}

// exitErr is an exit code with nothing to print: the output already said
// it (a plan's --detailed-exitcode).
type exitErr int

func (e exitErr) Error() string {
	return fmt.Sprintf("exit %d", int(e))
}

// needsYes is a prompt that cannot be asked (no terminal, or --json) and was
// not answered with --yes: nothing changed, and a script can tell that from a
// failure by exit code 3.
type needsYes struct{ q string }

func (e needsYes) Error() string {
	return "refusing without --yes (non-interactive): " + e.q
}

// exitCode: 0 fine, 2 usage, 3 needs --yes, 1 everything else.
func exitCode(err error) int {
	var u usageErr
	var x exitErr
	var ny needsYes
	switch {
	case err == nil:
		return 0
	case errors.As(err, &ny):
		return 3
	case errors.As(err, &x):
		return int(x)
	case errors.As(err, &u), strings.HasPrefix(err.Error(), "unknown command"),
		strings.HasPrefix(err.Error(), "unknown flag"), strings.HasPrefix(err.Error(), "unknown shorthand"):
		return 2
	}
	return 1
}

func (a *app) fail(err error) int {
	code := exitCode(err)
	if _, quiet := err.(exitErr); quiet {
		return code
	}
	if a.json {
		body := map[string]any{"error": err.Error(), "code": code, "status": 0}
		var e *apiErr
		if errors.As(err, &e) {
			body["status"] = e.Status
			if e.Field != "" {
				body["field"] = e.Field
			}
		}
		b, _ := json.Marshal(body)
		_, _ = fmt.Fprintln(a.errw, string(b))
	} else {
		_, _ = fmt.Fprintln(a.errw, "error:", err)
	}
	return code
}

// ---- HTTP ----

// request sends body as JSON (nil = none) and returns the raw response;
// a non-2xx is an apiErr.
func (a *app) request(method, path string, body any) (*http.Response, error) {
	key := a.env("KEY", a.cfg.Key)
	if a.server() == "" || (key == "" && path != "/auth/exchange") {
		return nil, errors.New("not logged in; run stkr login <url>")
	}
	var r io.Reader
	if body != nil {
		if rd, ok := body.(io.Reader); ok {
			r = rd
		} else {
			b, err := json.Marshal(body)
			if err != nil {
				return nil, err
			}
			r = bytes.NewReader(b)
		}
	}
	req, err := http.NewRequestWithContext(a.ctx, method, strings.TrimRight(a.server(), "/")+"/api/v1"+path, r)
	if err != nil {
		return nil, err
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	if strings.HasSuffix(path, "/events") || strings.Contains(path, "/logs/stream") {
		req.Header.Set("Accept", "text/event-stream") // the server's request timeout skips these
	}
	if _, raw := body.(io.Reader); raw {
		req.Header.Set("Content-Type", "application/octet-stream")
	} else if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := a.client.Do(req)
	if err != nil {
		if a.ctx.Err() != nil {
			return nil, err
		}
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		if os.IsTimeout(err) {
			err = errors.New("timed out")
		}
		return nil, fmt.Errorf("can't reach %s: %w", a.server(), err)
	}
	a.warnVersion(res)
	if res.StatusCode >= 300 {
		defer func() { _ = res.Body.Close() }()
		e := &apiErr{Status: res.StatusCode, location: res.Header.Get("Location")}
		if b, _ := io.ReadAll(res.Body); json.Unmarshal(b, e) != nil || e.Msg == "" {
			e.Msg = http.StatusText(res.StatusCode)
		}
		if res.StatusCode == http.StatusNotFound && strings.EqualFold(e.Msg, http.StatusText(404)) {
			e.Msg = notFound(path)
		}
		if !settingsPath(path) { // --set takes knob names: keep them
			e.Msg = flagMsg(e.Field, e.Msg)
		}
		return nil, e
	}
	return res, nil
}

// warnVersion prints, once per process and to stderr only, that the CLI and
// the server run different builds. The command carries on.
func (a *app) warnVersion(res *http.Response) {
	if m := versionWarning(a.ver, res.Header.Get("Stackr-Version")); m != "" {
		a.warnOnce.Do(func() { _, _ = fmt.Fprintln(a.errw, m) })
	}
}

// callAsk is call for a change that may flip addresses or move envs. A 409
// with a list and a code (a plain refusal has a code too, but no list) prints
// the list and asks y/N (--yes goes on after printing it); the call is then
// sent again with confirm set to that code. A list that changed in between is
// printed and the call stops.
func (a *app) callAsk(method, path string, body map[string]any) (any, error) {
	v, err := a.call(method, path, body)
	var ask *apiErr
	if !errors.As(err, &ask) || ask.Status != http.StatusConflict || ask.Code == "" || len(ask.lines()) == 0 {
		return v, err
	}
	a.say("%s", "This change:")
	for _, l := range ask.lines() {
		a.say("  %s", l)
	}
	if err := a.confirm("Go ahead?"); err != nil {
		return nil, err
	}
	b := map[string]any{}
	for k, x := range body {
		b[k] = x
	}
	b["confirm"] = ask.Code
	v, err = a.call(method, path, b)
	var again *apiErr
	if errors.As(err, &again) && again.Code != ask.Code && len(again.lines()) > 0 {
		a.say("%s", "The list changed meanwhile. Nothing was done:")
		for _, l := range again.lines() {
			a.say("  %s", l)
		}
	}
	return v, err
}

// call is request plus a decoded JSON answer (nil on 204).
func (a *app) call(method, path string, body any) (any, error) {
	res, err := a.request(method, path, body)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode == http.StatusNoContent {
		return nil, nil
	}
	d := json.NewDecoder(res.Body)
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return v, nil
}

// ---- output ----

// show prints v: JSON under --json, else a table of cols for a list, or
// the cols of one object as KEY VALUE rows (every scalar when none named).
func (a *app) show(v any, cols ...string) error {
	if a.json {
		if v == nil {
			return nil
		}
		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(a.out, string(b))
		return err
	}
	switch v := v.(type) {
	case []any:
		if _, rec := firstOf(v).(map[string]any); len(cols) == 0 && !rec { // plain values, one per line
			for _, it := range v {
				_, _ = fmt.Fprintln(a.out, cell(it))
			}
			return nil
		}
		// a "state?" column shows only when a row has the field
		var shown []string
		for _, c := range cols {
			name, optional := strings.CutSuffix(c, "?")
			if !optional || slices.ContainsFunc(v, func(it any) bool { m, _ := it.(map[string]any); _, ok := m[name]; return ok }) {
				shown = append(shown, name)
			}
		}
		cols = shown
		rows := make([][]string, 0, len(v))
		for _, it := range v {
			m, _ := it.(map[string]any)
			row := make([]string, len(cols))
			for i, c := range cols {
				if x, ok := m[c]; ok {
					// a row is one line: a multi-line value (a job's psql
					// error) shows its first line; get prints it whole
					first, _, _ := strings.Cut(strings.TrimSpace(a.cell(c, x)), "\n")
					row[i] = strings.TrimSpace(first)
				} else {
					row[i] = "n/a" // this kind has no such field
				}
			}
			rows = append(rows, row)
		}
		a.table(cols, rows)
	case map[string]any:
		if len(cols) == 0 {
			for k, x := range v {
				switch x.(type) {
				case map[string]any, []any:
				default:
					cols = append(cols, k)
				}
			}
			sort.Strings(cols)
		}
		rows := make([][]string, 0, len(cols))
		for _, c := range cols {
			rows = append(rows, []string{c, a.cell(c, v[c])})
		}
		a.render(nil, rows, false)
	case nil:
	default:
		_, _ = fmt.Fprintln(a.out, cell(v))
	}
	return nil
}

func firstOf(v []any) any {
	if len(v) == 0 {
		return nil
	}
	return v[0]
}

// cell is a column's value as shown: a time (*_at, next_run) on this
// machine's clock.
func (a *app) cell(col string, v any) string {
	if strings.HasSuffix(col, "_at") || col == "next_run" {
		return a.stamp(cell(v), stampLayout)
	}
	if v != nil {
		switch col {
		case "cpu_ms":
			return span(time.Duration(num(v)) * time.Millisecond)
		case "peak_mem_bytes":
			return metricText(num(v), "bytes")
		}
	}
	return cell(v)
}

// span is a duration as the panel spells one (service.HumanDuration):
// "0.4 s", "42 s", "1 min 1 s", "3 h 20 min".
func span(d time.Duration) string {
	switch {
	case d < time.Minute:
		return metricText(d.Seconds(), "s")
	case d < time.Hour:
		d = d.Round(time.Second)
		return fmt.Sprintf("%d min %d s", int(d/time.Minute), int(d%time.Minute/time.Second))
	}
	d = d.Round(time.Minute)
	return fmt.Sprintf("%d h %d min", int(d/time.Hour), int(d%time.Hour/time.Minute))
}

// stampLayout is how a table spells a time: the zone named.
const stampLayout = "2006-01-02 15:04:05 MST"

// stamp is an API time (RFC 3339) in layout, in this machine's zone or in
// UTC under --utc; anything else comes back as it is.
func (a *app) stamp(s, layout string) string {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return s
	}
	if a.utc {
		return t.UTC().Format(layout)
	}
	return t.Local().Format(layout)
}

func cell(v any) string {
	switch v := v.(type) {
	case nil:
		return "(none)"
	case string:
		if v == "" {
			return "(none)"
		}
		return v
	case map[string]any, []any:
		b, _ := json.Marshal(v)
		return string(b)
	}
	return fmt.Sprint(v)
}

// termWidth is the terminal's width, 0 when stdout is not one. A var so
// tests can fake a narrow terminal.
var termWidth = func() int {
	w, _, err := term.GetSize(int(os.Stdout.Fd()))
	if err != nil {
		return 0
	}
	return w
}

// fit cuts each cell to its share of the terminal width, with an ellipsis.
// A column keeps at least 8 columns; piped output is never cut.
func (a *app) fit(header []string, rows [][]string) {
	w := termWidth()
	if w <= 0 || len(rows) == 0 {
		return
	}
	n := len(rows[0])
	widths := make([]int, n)
	for _, r := range append([][]string{header}, rows...) {
		for i, c := range r {
			if l := utf8.RuneCountInString(c); i < n && l > widths[i] {
				widths[i] = l
			}
		}
	}
	for { // shave the widest column until the row fits (2 spaces between)
		sum, widest := 2*(n-1), 0
		for i, l := range widths {
			sum += l
			if l > widths[widest] {
				widest = i
			}
		}
		if sum <= w || widths[widest] <= 8 {
			break
		}
		widths[widest]--
	}
	for _, r := range rows {
		for i, c := range r {
			if i < n && utf8.RuneCountInString(c) > widths[i] {
				r[i] = string([]rune(c)[:widths[i]-3]) + "..."
			}
		}
	}
}

// table: a header on a terminal, bare tab-separated rows when piped (so
// cut -f2 works), "(none)" on stderr when empty so stdout stays empty.
// ponytail: tabwriter columns, no borders; lipgloss if anyone misses them.
func (a *app) table(header []string, rows [][]string) { a.render(header, rows, true) }

// render is table; cut false never shaves a cell (a single record's values wrap).
func (a *app) render(header []string, rows [][]string, cut bool) {
	if len(rows) == 0 {
		_, _ = fmt.Fprintln(a.errw, "(none)")
		return
	}
	if !a.tty {
		for _, r := range rows {
			_, _ = fmt.Fprintln(a.out, strings.Join(r, "\t"))
		}
		return
	}
	if cut {
		a.fit(header, rows)
	}
	w := tabwriter.NewWriter(a.out, 0, 4, 2, ' ', 0)
	if header != nil {
		h := make([]string, len(header))
		for i, c := range header {
			h[i] = strings.ToUpper(c)
		}
		_, _ = fmt.Fprintln(w, strings.Join(h, "\t"))
	}
	for _, r := range rows {
		_, _ = fmt.Fprintln(w, strings.Join(r, "\t"))
	}
	_ = w.Flush()
}

// say is a human line: stderr under --json, so stdout stays the document.
func (a *app) say(format string, args ...any) {
	w := a.out
	if a.json {
		w = a.errw
	}
	_, _ = fmt.Fprintf(w, format+"\n", args...)
}

// ---- prompts ----

// confirm asks q. -y skips it; with --json or no terminal and no -y it
// refuses, naming the question. -y never means force.
func (a *app) confirm(q string) error {
	if a.yes {
		return nil
	}
	if a.json || !a.tty {
		return needsYes{q}
	}
	_, _ = fmt.Fprintf(a.errw, "%s [y/N] ", q)
	line, _ := a.in.ReadString('\n')
	if s := strings.ToLower(strings.TrimSpace(line)); s != "y" && s != "yes" {
		return errors.New("stopped")
	}
	return nil
}

// secret: the flag (documented as "prefer the prompt"), then env, then a
// masked prompt; piped input gives one whole line.
func (a *app) secret(flagVal, env, prompt string) (string, error) {
	if flagVal != "" {
		return flagVal, nil
	}
	if v := os.Getenv(env); v != "" {
		return v, nil
	}
	if a.tty {
		_, _ = fmt.Fprint(a.errw, prompt+": ")
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		_, _ = fmt.Fprintln(a.errw)
		return string(b), err
	}
	if a.json {
		return "", fmt.Errorf("%s: pass it in %s", prompt, env)
	}
	line, err := a.in.ReadString('\n')
	if line = strings.TrimRight(line, "\r\n"); line == "" {
		return "", fmt.Errorf("%s: none given (flag, %s or stdin)", prompt, env)
	}
	return line, err
}

// changed builds a body from the flags the user actually gave: key per
// flag, typed by the flag. Nothing given is nil (B1, B21, B22).
func changed(c *cobra.Command, keys map[string]string) (map[string]any, error) {
	body := map[string]any{}
	var err error
	c.Flags().Visit(func(f *pflag.Flag) {
		key, ok := keys[f.Name]
		if !ok || err != nil {
			return
		}
		s := f.Value.String()
		switch f.Value.Type() {
		case "int":
			body[key], err = strconv.Atoi(s)
		case "float64":
			body[key], err = strconv.ParseFloat(s, 64)
		case "bool":
			body[key], err = strconv.ParseBool(s)
		default:
			if key == "health_http_status" {
				body[key], err = healthStatus(s)
			} else {
				body[key] = s
			}
		}
	})
	if len(body) == 0 {
		return nil, err
	}
	return body, err
}

// closest is the entry of have within two edits of want, or "".
func closest(want string, have []string) string {
	best, bd := "", 3
	for _, h := range have {
		if d := editDistance(want, h); d < bd {
			best, bd = h, d
		}
	}
	return best
}

// editDistance is the Levenshtein distance between a and b.
func editDistance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	prev := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur := make([]int, len(rb)+1)
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(rb)]
}
