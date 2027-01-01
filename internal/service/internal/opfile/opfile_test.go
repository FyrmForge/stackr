package opfile

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
)

// base is a file that checks. Tests change it with with.
const base = `contract: 1
name: tinykv
label: TinyKV
description: A small key value store.
version: "1.4.0"
image: docker.io/example/tinykv:1.4.0
port: 6379
start:
  script: |
    exec tinykv-server
env:
  TZ: UTC
volumes:
  - /data
restart: unless-stopped
slices:
  noun: database
  first: 1
  max: 63
actions:
  ready:
    script: |
      tinykv-cli ping
  slice_ensure:
    command:
      - tinykv-op
      - slice-ensure
  slice_drop:
    script: |
      tinykv-op slice-drop
  grant_ensure:
    script: |
      tinykv-op grant-ensure
    secrets: stdin
  grant_drop:
    script: |
      tinykv-op grant-drop
outputs:
  url:
    value: tinykv://{user}:{password}@{host}:{port}/{slot}
  host:
    value: "{host}"
`

// with returns base with each old, new pair replaced once.
func with(t *testing.T, pairs ...string) string {
	t.Helper()
	s := base
	for i := 0; i < len(pairs); i += 2 {
		if !strings.Contains(s, pairs[i]) {
			t.Fatalf("base has no %q", pairs[i])
		}
		s = strings.Replace(s, pairs[i], pairs[i+1], 1)
	}
	return s
}

func mustParse(t *testing.T, text string) *File {
	t.Helper()
	f, err := Parse([]byte(text), nil)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return f
}

func TestParseValid(t *testing.T) {
	f := mustParse(t, base)
	if f.Name != "tinykv" || f.Port != 6379 || f.Restart != "unless-stopped" {
		t.Fatalf("scalars: %+v", f)
	}
	if f.Raw != base {
		t.Error("Raw is not the text read")
	}
	sum := sha256.Sum256([]byte(base))
	if f.Hash != hex.EncodeToString(sum[:]) {
		t.Error("Hash is not the sha256 of the bytes")
	}
	if first, last, ok := f.Slots(); !ok || first != 1 || last != 63 {
		t.Errorf("Slots = %d, %d, %v", first, last, ok)
	}
	if got := f.Actions["ready"].Timeout; got != 5*time.Second {
		t.Errorf("ready timeout = %v, want 5s", got)
	}
	if got := f.Actions["slice_ensure"].Timeout; got != 30*time.Second {
		t.Errorf("slice_ensure timeout = %v, want 30s", got)
	}
	if !f.Actions["grant_ensure"].SecretsOnStdin || f.Actions["slice_ensure"].SecretsOnStdin {
		t.Error("secrets delivery is wrong")
	}
	if got, want := f.Start.Argv(), []string{"sh", "-eu", "-c", "exec tinykv-server\n"}; !slices.Equal(got, want) {
		t.Errorf("start argv = %q", got)
	}
	if got := f.Actions["slice_ensure"].Argv(); !slices.Equal(got, []string{"tinykv-op", "slice-ensure"}) {
		t.Errorf("command argv = %q", got)
	}
}

func TestParseDefaultFirst(t *testing.T) {
	f := mustParse(t, with(t, "  first: 1\n", ""))
	if first, _, ok := f.Slots(); !ok || first != 1 {
		t.Errorf("first = %d, ok %v, want default 1", first, ok)
	}
}

func TestParseRefusals(t *testing.T) {
	tests := []struct {
		name    string
		data    string
		builtin func(string) bool
		field   string
	}{
		{"empty", "", nil, ""},
		{"too large", strings.Repeat("#", MaxSize+1), nil, ""},
		{"two documents", base + "---\ncontract: 1\n", nil, ""},
		{"unknown key", with(t, "restart: unless-stopped\n", "restart: unless-stopped\nflavour: x\n"), nil, `"flavour"`},
		{"unknown output key", with(t, `    value: "{host}"`, "    value: \"{host}\"\n    secret: true"), nil, `"secret"`},
		{"duplicate key", with(t, "port: 6379\n", "port: 6379\nport: 6380\n"), nil, ""},
		{"wrong type", with(t, "port: 6379", "port: many"), nil, ""},
		{"contract 2", with(t, "contract: 1", "contract: 2"), nil, "contract"},
		{"long note", with(t, "noun: database", "noun: database\n  note: "+strings.Repeat("a", 201)), nil, "slices.note"},
		{"two line note", with(t, "noun: database", `noun: database`+"\n"+`  note: "a\nb"`), nil, "slices.note"},
		{"blank note", with(t, "noun: database", "noun: database\n  note: \"  \""), nil, "slices.note"},
		{"name capitals", with(t, "name: tinykv", "name: TinyKV"), nil, "name"},
		{"name is built in", base, func(n string) bool { return n == "tinykv" }, "name"},
		{"label empty", with(t, "label: TinyKV", `label: ""`), nil, "label"},
		{"description long", with(t, "A small key value store.", strings.Repeat("a", 201)), nil, "description"},
		{"description control", with(t, "A small key value store.", `"A small\x01 store."`), nil, "description"},
		{"version empty", with(t, `version: "1.4.0"`, `version: ""`), nil, "version"},
		{"image no tag", with(t, "docker.io/example/tinykv:1.4.0\n", "docker.io/example/tinykv\n"), nil, "image"},
		{"image bad", with(t, "docker.io/example/tinykv:1.4.0", "docker.io/Example/TinyKV:1.4.0"), nil, "image"},
		{"digest short", with(t, "docker.io/example/tinykv:1.4.0", "docker.io/example/tinykv:1.4.0@sha256:abc"), nil, "image"},
		{"port zero", with(t, "port: 6379", "port: 0"), nil, "port"},
		{"port too big", with(t, "port: 6379", "port: 70000"), nil, "port"},
		{"start both", with(t, "start:\n  script: |\n    exec tinykv-server\n", "start:\n  script: |\n    exec tinykv-server\n  command:\n    - tinykv-server\n"), nil, "start"},
		{"env bad name", with(t, "  TZ: UTC", "  1TZ: UTC"), nil, "env"},
		{"env stackr name", with(t, "  TZ: UTC", "  STACKR_X: 1"), nil, "env.STACKR_X"},
		{"env PASSWORD", with(t, "  TZ: UTC", "  PASSWORD: x"), nil, "env.PASSWORD"},
		{"env placeholder", with(t, "  TZ: UTC", `  TZ: "{user}"`), nil, "env.TZ"},
		{"volume relative", with(t, "  - /data\n", "  - data\n"), nil, "volumes[0]"},
		{"volume root", with(t, "  - /data\n", "  - /\n"), nil, "volumes[0]"},
		{"volume trailing slash", with(t, "  - /data\n", "  - /data/\n"), nil, "volumes[0]"},
		{"volume twice", with(t, "  - /data\n", "  - /data\n  - /data\n"), nil, "volumes[1]"},
		{"volumes none", with(t, "volumes:\n  - /data\n", "volumes: []\n"), nil, "volumes"},
		{"restart bad", with(t, "restart: unless-stopped", "restart: sometimes"), nil, "restart"},
		{"first negative", with(t, "first: 1", "first: -1"), nil, "slices.first"},
		{"max negative", with(t, "max: 63", "max: -1"), nil, "slices.max"},
		{"max zero", with(t, "max: 63", "max: 0"), nil, "slices.max"},
		{"max zero no first", with(t, "  first: 1\n", "", "max: 63", "max: 0"), nil, "slices.max"},
		{"slices missing", with(t, "slices:\n  noun: database\n  first: 1\n  max: 63\n", ""), nil, "slices"},
		{"first without max", with(t, "  max: 63\n", ""), nil, "slices.first"},
		{"slots past limit", with(t, "first: 1", "first: 2", "max: 63", "max: 100000"), nil, "slices.max"},
		{"noun empty", with(t, "noun: database", `noun: ""`), nil, "slices.noun"},
		{"unknown action", with(t, "  grant_drop:\n", "  pizza:\n    script: |\n      x\n  grant_drop:\n"), nil, "actions"},
		{"required action missing", with(t, "  slice_drop:\n    script: |\n      tinykv-op slice-drop\n", ""), nil, "actions"},
		{"action no script or command", with(t, "  ready:\n    script: |\n      tinykv-cli ping\n", "  ready:\n    timeout: 5\n"), nil, "actions.ready"},
		{"action both", with(t, "  ready:\n", "  ready:\n    command:\n      - x\n"), nil, "actions.ready"},
		{"timeout zero", with(t, "  ready:\n", "  ready:\n    timeout: 0\n"), nil, "actions.ready.timeout"},
		{"timeout 61", with(t, "  ready:\n", "  ready:\n    timeout: 61\n"), nil, "actions.ready.timeout"},
		{"secrets on ready", with(t, "  ready:\n", "  ready:\n    secrets: stdin\n"), nil, "actions.ready.secrets"},
		{"secrets on slice_ensure", with(t, "      - slice-ensure\n", "      - slice-ensure\n    secrets: stdin\n"), nil, "actions.slice_ensure.secrets"},
		{"secrets value bad", with(t, "    secrets: stdin", "    secrets: pipe"), nil, "actions.grant_ensure.secrets"},
		{"command empty word", with(t, "      - slice-ensure", `      - ""`), nil, "actions.slice_ensure.command[1]"},
		{"output name bad", with(t, "  host:\n", "  Host:\n"), nil, "outputs"},
		{"output unknown placeholder", with(t, "{port}/{slot}", "{port}/{db}"), nil, "outputs.url.value"},
		{"output unclosed", with(t, "{port}/{slot}", "{port/{slot}"), nil, "outputs.url.value"},
		{"output stray brace", with(t, "{port}/{slot}", "{port}}/{slot}"), nil, "outputs.url.value"},
		{"output slot without max", with(t, "  first: 1\n  max: 63\n", ""), nil, "outputs.url.value"},
		{"outputs missing", with(t, "outputs:\n  url:\n    value: tinykv://{user}:{password}@{host}:{port}/{slot}\n  host:\n    value: \"{host}\"\n", ""), nil, "outputs"},
		{"script carriage return", with(t, "start:\n  script: |\n    exec tinykv-server\n", "start:\n  script: \"exec tinykv-server\\r\"\n"), nil, "start.script"},
		{"output empty", with(t, `value: "{host}"`, `value: ""`), nil, "outputs.host.value"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			builtin := tc.builtin
			if builtin == nil {
				builtin = func(string) bool { return false }
			}
			_, err := Parse([]byte(tc.data), builtin)
			if err == nil {
				t.Fatal("Parse accepted the file")
			}
			inv, ok := errs.IsInvalid(err)
			if !ok {
				t.Fatalf("error %T is not errs.Invalid: %v", err, err)
			}
			if inv.Field != tc.field {
				t.Errorf("field = %q, want %q (msg %q)", inv.Field, tc.field, inv.Msg)
			}
			if inv.Msg == "" || strings.Contains(inv.Msg, "\n") {
				t.Errorf("message is not one sentence: %q", inv.Msg)
			}
		})
	}
}

func TestRender(t *testing.T) {
	f := mustParse(t, base)
	got := f.Render(Values{User: "u", Password: "p{slot}{host}", Host: "h", Port: 6379, Slot: 3, Slice: "s"})
	want := []Output{
		{Name: "host", Value: "h", Secret: false},
		{Name: "url", Value: "tinykv://u:p{slot}{host}@h:6379/3", Secret: true},
	}
	if !slices.Equal(got, want) {
		t.Errorf("Render = %+v, want %+v", got, want)
	}
}

func TestArgvSecrets(t *testing.T) {
	tests := []struct {
		script string
		want   bool
	}{
		{`exec tinykv-server --requirepass "$PASSWORD"`, true},
		{`exec tinykv-server --requirepass "${PASSWORD}"`, true},
		{`tinykv-cli -a $(printf '%s' "$PASSWORD") ping`, true},
		{`echo "$(tinykv-cli -a $PASSWORD ping)"`, true},
		{"tinykv-op grant-ensure --pw=`printf '%s' $PASSWORD`", true},
		{`env TK_PW=$PASSWORD tinykv-server`, true},
		{`printf '%s' "$PASSWORD" | tinykv-cli --stdin`, false},
		{"PW=$PASSWORD\nexport PW", false},
		{"if [ -n \"$PASSWORD\" ]; then\n  echo ok\nfi", false},
		{`tinykv-cli --password-file "$PASSWORD_FILE"`, false},
		{`echo 'the $PASSWORD'`, false},
		{`tinykv-cli -a "\$PASSWORD"`, false},
		{`read -r pw`, false},
		{`exec tinykv-server`, false},
		{`tinykv-cli -a ${PASSWORD:-x}`, true},
		{`tinykv-cli ${PASSWORD%x}`, true},
		{`tinykv-cli ${PASSWORD_FILE}`, false},
		{`sh -c "tinykv-cli -a $PASSWORD"`, true},
		{`tinykv-op grant-ensure 2>/dev/null; echo "$PASSWORD" | tinykv-cli`, false},
	}
	for _, tc := range tests {
		f := &File{Actions: map[string]Action{"grant_ensure": {Script: tc.script}}}
		got := len(f.ArgvSecrets()) == 1
		if got != tc.want {
			t.Errorf("ArgvSecrets(%q) flagged = %v, want %v", tc.script, got, tc.want)
		}
	}
}

func TestChanges(t *testing.T) {
	before := mustParse(t, base)
	tests := []struct {
		name string
		data string
		want []string
	}{
		{"same", base, nil},
		{"version", with(t, `version: "1.4.0"`, `version: "1.4.1"`),
			[]string{"The version changes from 1.4.0 to 1.4.1."}},
		{"image and port", with(t, "docker.io/example/tinykv:1.4.0", "docker.io/example/tinykv:1.5.0", "port: 6379", "port: 6380"),
			[]string{
				"The image changes from docker.io/example/tinykv:1.4.0 to docker.io/example/tinykv:1.5.0.",
				"The port changes from 6379 to 6380.",
			}},
		{"start removed", with(t, "start:\n  script: |\n    exec tinykv-server\n", ""),
			[]string{"The start is removed."}},
		{"start changed", with(t, "exec tinykv-server", "exec tinykv-server --fast"),
			[]string{"The start changes."}},
		{"env", with(t, "  TZ: UTC", "  TZ: CET\n  LANG: C"),
			[]string{"The env LANG is added.", "The env TZ changes."}},
		{"volumes", with(t, "  - /data\n", "  - /other\n"),
			[]string{"The volume /other is added.", "The volume /data is removed."}},
		{"restart", with(t, "restart: unless-stopped", "restart: always"),
			[]string{"The restart policy changes from unless-stopped to always."}},
		{"restart to none", with(t, "restart: unless-stopped\n", ""),
			[]string{"The restart policy changes from unless-stopped to none."}},
		{"slices", with(t, "noun: database", "noun: tenant", "max: 63", "max: 100"),
			[]string{"The slice noun changes from database to tenant.", "The slot range changes from 1..63 to 1..100."}},
		{"note added", with(t, "noun: database", "noun: database\n  note: Channels are shared."),
			[]string{"The slice note is added: Channels are shared."}},
		{"action changed", with(t, "tinykv-cli ping", "tinykv-cli ping --x"),
			[]string{"The action ready changes."}},
		{"secret delivery", with(t, "    secrets: stdin\n", ""),
			[]string{"The secrets of action grant_ensure move from stdin to env."}},
		{"action added", with(t, "  grant_drop:\n", "  observe:\n    script: |\n      tinykv-cli info\n  grant_drop:\n"),
			[]string{"The action observe is added."}},
		{"output added", with(t, "outputs:\n  url:", "outputs:\n  dsn:\n    value: tinykv://{host}\n  url:"),
			[]string{"The output dsn is added."}},
		{"label and description", with(t, "label: TinyKV", "label: Tiny KV", "A small key value store.", "A tiny store."),
			[]string{"The label changes from TinyKV to Tiny KV.", "The description changes."}},
		{"slots removed", with(t, "  first: 1\n  max: 63\n", "", "/{slot}", ""),
			[]string{"Slots are removed.", "The output url changes."}},
		{"output changed", with(t, `value: "{host}"`, `value: "{host}:{port}"`),
			[]string{"The output host changes."}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			after := mustParse(t, tc.data)
			if got := Changes(before, after); !slices.Equal(got, tc.want) {
				t.Errorf("Changes = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestChangesNil(t *testing.T) {
	if got := Changes(nil, mustParse(t, base)); got != nil {
		t.Errorf("Changes with a nil side = %q", got)
	}
}

func TestSlotsAbsent(t *testing.T) {
	f := mustParse(t, with(t, "  first: 1\n  max: 63\n", "", "/{slot}", ""))
	if _, _, ok := f.Slots(); ok {
		t.Error("Slots ok with no max")
	}
}

func TestChangesSlotsAdded(t *testing.T) {
	before := mustParse(t, with(t, "  first: 1\n  max: 63\n", "", "/{slot}", ""))
	want := []string{"Slots are added.", "The output url changes."}
	if got := Changes(before, mustParse(t, base)); !slices.Equal(got, want) {
		t.Errorf("Changes = %q, want %q", got, want)
	}
}

func TestActionArgvIsCopied(t *testing.T) {
	a := Action{Command: []string{"x", "y"}}
	a.Argv()[0] = "changed"
	if a.Command[0] != "x" {
		t.Error("Argv shares the command slice")
	}
}

func TestSliceNote(t *testing.T) {
	note := strings.Repeat("é", 200)
	f := mustParse(t, with(t, "noun: database", "noun: database\n  note: "+note))
	if f.Slices.Note != note {
		t.Fatalf("note = %q", f.Slices.Note)
	}
	if got := Changes(f, mustParse(t, base)); !slices.Equal(got, []string{"The slice note is removed."}) {
		t.Errorf("Changes = %q", got)
	}
}

func TestArgvSecretsInCommand(t *testing.T) {
	tests := []struct {
		command []string
		want    bool
	}{
		{[]string{"sh", "-c", `tinykv-cli -a "$PASSWORD" ping`}, true},
		{[]string{"/bin/bash", "-eu", "-c", "tinykv-cli -a $PASSWORD"}, true},
		{[]string{"sh", "-ec", `tinykv-cli -a "${PASSWORD}"`}, true},
		{[]string{"sh", "-c", `printf '%s' "$PASSWORD" | tinykv-cli --stdin`}, false},
		{[]string{"sh", "-c"}, false},
		{[]string{"tinykv-cli", "-a", "$PASSWORD"}, false},
		{[]string{"tinykv-op", "grant-ensure"}, false},
	}
	for _, tc := range tests {
		f := &File{Actions: map[string]Action{"grant_ensure": {Command: tc.command}}}
		if got := len(f.ArgvSecrets()) == 1; got != tc.want {
			t.Errorf("ArgvSecrets(%q) flagged = %v, want %v", tc.command, got, tc.want)
		}
	}
}

// A YAML error names the line when the parser gives one, and says a key is
// there twice. It never echoes the file beyond a key name.
func TestYAMLErrors(t *testing.T) {
	tests := []struct {
		text, want string
	}{
		{"name: [", "the YAML is wrong or a value has the wrong type near line 1"},
		{"name: tinykv\nname: other\n", `the key "name" is there twice, at lines 1 and 2`},
		{"name: tinykv\nlabel: &x 1\nversion: *y\n", "the YAML is wrong: an alias (*name) has no anchor (&name) before it"},
		{"name: tinykv\nlabel: !!int x\n", "the YAML is wrong: a value has the wrong type"},
	}
	for _, tc := range tests {
		_, err := Parse([]byte(tc.text), func(string) bool { return false })
		if err == nil || err.Error() != tc.want {
			t.Errorf("Parse(%q) = %v, want %q", tc.text, err, tc.want)
		}
	}
}
