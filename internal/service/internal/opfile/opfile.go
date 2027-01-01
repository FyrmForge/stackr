// Package opfile reads and checks the operator file of an outside operator
// (contract 1). An admin imports the file, but its text is still untrusted: it
// is size capped, parsed strictly, and every value is checked before anything
// else sees it.
package opfile

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	cname "github.com/google/go-containerregistry/pkg/name"
	"go.yaml.in/yaml/v3"

	"github.com/FyrmForge/stackr/internal/service/errs"
)

const (
	// MaxSize is the most bytes of operator file stackr parses.
	MaxSize = 64 << 10
	// Contract is the operator contract this stackr serves.
	Contract = 1
	// MaxSlot is the highest slot number an engine may use.
	MaxSlot = 100000
)

var (
	requiredActions = []string{"ready", "slice_ensure", "slice_drop", "grant_ensure", "grant_drop"}
	optionalActions = []string{"restored", "observe"}
	restartPolicies = []string{"no", "on-failure", "unless-stopped", "always"}
	// placeholders are the only {name} an output template may hold.
	placeholders = []string{"user", "password", "host", "port", "slot", "slice"}
	// builtins run inside the shell, so a secret handed to them never reaches
	// the argv of a process.
	builtins = []string{"printf", "echo", "read", "export", "test", "[", "true", "false", ":", "cd", "set", "shift", "exit", "return", "local", "unset", "for", "case"}
	// shells run a -c body as a script.
	shells = []string{"sh", "bash", "dash", "ash", "ksh", "zsh"}
	// keywords only shape a command, they never run one.
	keywords = []string{"if", "then", "else", "elif", "fi", "do", "done", "while", "until", "!", "{", "}"}

	nameRe      = regexp.MustCompile(`^[a-z][a-z0-9-]{1,31}$`)
	envNameRe   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
	outputRe    = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	envHolderRe = regexp.MustCompile(`\{[a-z_]+\}`)
	notFoundRe  = regexp.MustCompile(`line (\d+): field (\S+) not found`)
	dupKeyRe    = regexp.MustCompile(`line (\d+): mapping key "([^"]*)" already defined at line (\d+)`)
	lineRe      = regexp.MustCompile(`line (\d+)`)
	// secretRef matches any expansion of exactly the variable PASSWORD, such as
	// $PASSWORD, ${PASSWORD:-x} or ${PASSWORD%x}, and not $PASSWORD_FILE.
	secretRef  = regexp.MustCompile(`\$(\{PASSWORD([^A-Za-z0-9_]|$)|PASSWORD([^A-Za-z0-9_]|$))`)
	assignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)
	digestRe   = regexp.MustCompile(`^@sha256:[0-9a-f]{64}$`)
)

// File is a checked operator file. Only Parse makes one.
type File struct {
	Contract    int
	Name        string
	Label       string
	Description string
	Version     string
	Image       string
	Port        int
	// Start is nil when the image's own entrypoint and command run.
	Start   *Action
	Env     map[string]string
	Volumes []string
	// Restart is "" when the file leaves it out.
	Restart string
	// Slices is always set; Max 0 means the engine uses no slot numbers.
	Slices  Slices
	Actions map[string]Action
	// Outputs maps an output name to its template.
	Outputs map[string]string
	// Raw is the text Parse read, kept to store and parse again.
	Raw string
	// Hash is the hex sha256 of Raw.
	Hash string
}

// Slices is how many slots an engine has, and what a person calls one.
type Slices struct {
	Noun string
	// Note is one line the panel shows where a slice is added and on a slice.
	Note  string
	First int
	Max   int
}

// Action is one script or command the engine runs.
type Action struct {
	Script  string
	Command []string
	Timeout time.Duration
	// SecretsOnStdin is true when the password comes on stdin rather than in env.
	SecretsOnStdin bool
}

// Argv is what runs: a script as sh -eu -c <script>, a command as written.
func (a Action) Argv() []string {
	if a.Script != "" {
		return []string{"sh", "-eu", "-c", a.Script}
	}
	return slices.Clone(a.Command)
}

// Values are what a template is filled with.
type Values struct {
	User     string
	Password string
	Host     string
	Port     int
	Slot     int
	Slice    string
}

// Output is one rendered output. Secret is true when its template holds
// {password}.
type Output struct {
	Name   string
	Value  string
	Secret bool
}

// Slots is the first and last slot number, ok false when the engine uses none.
func (f *File) Slots() (first, last int, ok bool) {
	if f.Slices.Max == 0 {
		return 0, 0, false
	}
	return f.Slices.First, f.Slices.First + f.Slices.Max - 1, true
}

// Render fills every output template in one pass, so a value that holds
// "{slot}" is never expanded again. Outputs come back sorted by name.
func (f *File) Render(v Values) []Output {
	r := strings.NewReplacer(
		"{user}", v.User,
		"{password}", v.Password,
		"{host}", v.Host,
		"{port}", strconv.Itoa(v.Port),
		"{slot}", strconv.Itoa(v.Slot),
		"{slice}", v.Slice,
	)
	out := make([]Output, 0, len(f.Outputs))
	for _, n := range slices.Sorted(maps.Keys(f.Outputs)) {
		spec := f.Outputs[n]
		out = append(out, Output{Name: n, Value: r.Replace(spec), Secret: strings.Contains(spec, "{password}")})
	}
	return out
}

// ArgvSecrets names the actions whose script looks like it puts the password on
// the command line of an external program, where other processes can read it.
// A heuristic for a review warning, not a proof: it reads the script text and
// never runs it, and it does not follow variables or functions.
func (f *File) ArgvSecrets() []string {
	var out []string
	for _, n := range slices.Sorted(maps.Keys(f.Actions)) {
		if argvSecretAction(f.Actions[n]) {
			out = append(out, n)
		}
	}
	return out
}

// argvSecretAction is argvSecret for an action. A script is shell text. A
// command runs without a shell, so a literal $PASSWORD in it is not expanded;
// only the -c body of a shell is a script that can put the password in argv.
func argvSecretAction(a Action) bool {
	if a.Script != "" {
		return argvSecret(a.Script)
	}
	if len(a.Command) == 0 || !slices.Contains(shells, path.Base(a.Command[0])) {
		return false
	}
	for i := 1; i+1 < len(a.Command); i++ {
		if w := a.Command[i]; strings.HasPrefix(w, "-") && !strings.HasPrefix(w, "--") && strings.Contains(w, "c") {
			return argvSecret(a.Command[i+1])
		}
	}
	return false
}

// Changes says in plain sentences what differs between two checked files.
func Changes(before, after *File) []string {
	if before == nil || after == nil {
		return nil
	}
	var out []string
	add := func(format string, a ...any) { out = append(out, fmt.Sprintf(format, a...)) }

	if before.Label != after.Label {
		add("The label changes from %s to %s.", before.Label, after.Label)
	}
	if before.Description != after.Description {
		add("The description changes.")
	}
	if before.Version != after.Version {
		add("The version changes from %s to %s.", before.Version, after.Version)
	}
	if before.Image != after.Image {
		add("The image changes from %s to %s.", before.Image, after.Image)
	}
	if before.Port != after.Port {
		add("The port changes from %d to %d.", before.Port, after.Port)
	}
	switch {
	case before.Start == nil && after.Start != nil:
		add("The start is added.")
	case before.Start != nil && after.Start == nil:
		add("The start is removed.")
	case before.Start != nil && !sameAction(*before.Start, *after.Start):
		add("The start changes.")
	}
	for _, k := range sortedKeys(before.Env, after.Env) {
		bv, inBefore := before.Env[k]
		av, inAfter := after.Env[k]
		switch {
		case !inBefore:
			add("The env %s is added.", k)
		case !inAfter:
			add("The env %s is removed.", k)
		case bv != av:
			add("The env %s changes.", k)
		}
	}
	for _, v := range after.Volumes {
		if !slices.Contains(before.Volumes, v) {
			add("The volume %s is added.", v)
		}
	}
	for _, v := range before.Volumes {
		if !slices.Contains(after.Volumes, v) {
			add("The volume %s is removed.", v)
		}
	}
	if before.Restart != after.Restart {
		add("The restart policy changes from %s to %s.", orNone(before.Restart), orNone(after.Restart))
	}
	if before.Slices.Noun != after.Slices.Noun {
		add("The slice noun changes from %s to %s.", before.Slices.Noun, after.Slices.Noun)
	}
	switch b, a := before.Slices.Note, after.Slices.Note; {
	case b == a:
	case b == "":
		add("The slice note is added: %s", a)
	case a == "":
		add("The slice note is removed.")
	default:
		add("The slice note changes to: %s", a)
	}
	bf, bl, bok := before.Slots()
	af, al, aok := after.Slots()
	switch {
	case !bok && aok:
		add("Slots are added.")
	case bok && !aok:
		add("Slots are removed.")
	case bok && (bf != af || bl != al):
		add("The slot range changes from %d..%d to %d..%d.", bf, bl, af, al)
	}
	for _, n := range sortedKeys(before.Actions, after.Actions) {
		b, inBefore := before.Actions[n]
		a, inAfter := after.Actions[n]
		switch {
		case !inBefore:
			add("The action %s is added.", n)
		case !inAfter:
			add("The action %s is removed.", n)
		default:
			if b.SecretsOnStdin != a.SecretsOnStdin {
				add("The secrets of action %s move from %s to %s.", n, delivery(b), delivery(a))
			}
			if !sameAction(b, a) {
				add("The action %s changes.", n)
			}
		}
	}
	for _, n := range sortedKeys(before.Outputs, after.Outputs) {
		bv, inBefore := before.Outputs[n]
		av, inAfter := after.Outputs[n]
		switch {
		case !inBefore:
			add("The output %s is added.", n)
		case !inAfter:
			add("The output %s is removed.", n)
		case bv != av:
			add("The output %s changes.", n)
		}
	}
	return out
}

// Parse checks operator file text. builtin says whether a name belongs to an
// engine that is part of stackr, which an operator may not take.
func Parse(data []byte, builtin func(name string) bool) (*File, error) {
	if len(data) > MaxSize {
		return nil, errs.Invalidf("", "the file is larger than %d KB", MaxSize>>10)
	}
	var raw rawFile
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&raw); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errs.Invalidf("", "the file is empty")
		}
		return nil, yamlErr(err)
	}
	if err := dec.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return nil, errs.Invalidf("", "the file holds more than one YAML document")
	}
	f, err := check(&raw, builtin)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	f.Raw = string(data)
	f.Hash = hex.EncodeToString(sum[:])
	return f, nil
}

type rawFile struct {
	Contract    int                  `yaml:"contract"`
	Name        string               `yaml:"name"`
	Label       string               `yaml:"label"`
	Description string               `yaml:"description"`
	Version     string               `yaml:"version"`
	Image       string               `yaml:"image"`
	Port        int                  `yaml:"port"`
	Start       *rawCommand          `yaml:"start"`
	Env         map[string]string    `yaml:"env"`
	Volumes     []string             `yaml:"volumes"`
	Restart     string               `yaml:"restart"`
	Slices      *rawSlices           `yaml:"slices"`
	Actions     map[string]rawAction `yaml:"actions"`
	Outputs     map[string]rawOutput `yaml:"outputs"`
}

type rawCommand struct {
	Script  string   `yaml:"script"`
	Command []string `yaml:"command"`
}

type rawAction struct {
	Script  string   `yaml:"script"`
	Command []string `yaml:"command"`
	Timeout *int     `yaml:"timeout"`
	Secrets string   `yaml:"secrets"`
}

type rawSlices struct {
	Noun  string `yaml:"noun"`
	Note  string `yaml:"note"`
	First *int   `yaml:"first"`
	Max   *int   `yaml:"max"` // nil = left out: no slot numbers
}

type rawOutput struct {
	Value string `yaml:"value"`
}

func check(raw *rawFile, builtin func(string) bool) (*File, error) {
	if raw.Contract != Contract {
		return nil, errs.Invalidf("contract", "use contract: %d, the only contract this stackr serves", Contract)
	}
	if !nameRe.MatchString(raw.Name) {
		return nil, errs.Invalidf("name", "use 2 to 32 lower case letters, digits and dashes, starting with a letter")
	}
	if builtin != nil && builtin(raw.Name) {
		return nil, errs.Invalidf("name", "%s is the name of an engine built into stackr, pick another", strconv.Quote(raw.Name))
	}
	if err := checkLine("label", raw.Label, 40, true); err != nil {
		return nil, err
	}
	if err := checkLine("description", raw.Description, 200, false); err != nil {
		return nil, err
	}
	if err := checkLine("version", raw.Version, 64, true); err != nil {
		return nil, err
	}
	if err := checkLine("image", raw.Image, 300, true); err != nil {
		return nil, err
	}
	if _, err := cname.ParseReference(raw.Image); err != nil {
		return nil, errs.Invalidf("image", "this is not an image reference, such as docker.io/example/tinykv:1.4.0")
	}
	if last := raw.Image[strings.LastIndex(raw.Image, "/")+1:]; !strings.Contains(last, ":") && !strings.Contains(raw.Image, "@") {
		return nil, errs.Invalidf("image", "give a tag or a digest, such as name:1.4.0 or name@sha256:...")
	}
	if at := strings.Index(raw.Image, "@"); at >= 0 && !digestRe.MatchString(raw.Image[at:]) {
		return nil, errs.Invalidf("image", "the digest must be sha256 followed by 64 lower case hex digits")
	}
	if raw.Port < 1 || raw.Port > 65535 {
		return nil, errs.Invalidf("port", "use a port from 1 to 65535")
	}

	f := &File{
		Contract:    raw.Contract,
		Name:        raw.Name,
		Label:       raw.Label,
		Description: raw.Description,
		Version:     raw.Version,
		Image:       raw.Image,
		Port:        raw.Port,
	}

	if raw.Start != nil {
		a, err := checkCommand("start", raw.Start.Script, raw.Start.Command)
		if err != nil {
			return nil, err
		}
		f.Start = &a
	}

	if len(raw.Env) > 0 {
		f.Env = map[string]string{}
	}
	for _, k := range slices.Sorted(maps.Keys(raw.Env)) {
		v := raw.Env[k]
		if !envNameRe.MatchString(k) {
			return nil, errs.Invalidf("env", "%s is not a valid name, use letters, digits and underscores, not starting with a digit", strconv.Quote(k))
		}
		if strings.HasPrefix(k, "STACKR_") || k == "PASSWORD" {
			return nil, errs.Invalidf("env."+k, "stackr sets this name itself, pick another")
		}
		if err := checkLine("env."+k, v, 1000, false); err != nil {
			return nil, err
		}
		if envHolderRe.MatchString(v) {
			return nil, errs.Invalidf("env."+k, "env values are literal text, with no {placeholder}")
		}
		f.Env[k] = v
	}

	if len(raw.Volumes) == 0 {
		return nil, errs.Invalidf("volumes", "list at least one volume, such as /data")
	}
	for i, v := range raw.Volumes {
		field := fmt.Sprintf("volumes[%d]", i)
		if err := checkLine(field, v, 255, true); err != nil {
			return nil, err
		}
		if v == "/" || !path.IsAbs(v) || path.Clean(v) != v {
			return nil, errs.Invalidf(field, "use an absolute path such as /data, written clean and not as /")
		}
		if slices.Contains(raw.Volumes[:i], v) {
			return nil, errs.Invalidf(field, "this volume is listed twice")
		}
	}
	f.Volumes = slices.Clone(raw.Volumes)

	if raw.Restart != "" && !slices.Contains(restartPolicies, raw.Restart) {
		return nil, errs.Invalidf("restart", "use no, on-failure, unless-stopped or always")
	}
	f.Restart = raw.Restart

	if raw.Slices == nil {
		return nil, errs.Invalidf("slices", "give the slices block with a noun, such as noun: database")
	}
	if err := checkLine("slices.noun", raw.Slices.Noun, 32, true); err != nil {
		return nil, err
	}
	if err := checkLine("slices.note", raw.Slices.Note, 200, false); err != nil {
		return nil, err
	}
	first := 1
	if raw.Slices.First != nil {
		first = *raw.Slices.First
	}
	maxSlots := 0
	if raw.Slices.Max != nil {
		maxSlots = *raw.Slices.Max
		if maxSlots < 1 || maxSlots > MaxSlot {
			return nil, errs.Invalidf("slices.max", "use a count from 1 to %d, or leave it out", MaxSlot)
		}
	}
	if raw.Slices.Max == nil && raw.Slices.First != nil {
		return nil, errs.Invalidf("slices.first", "first needs max, the engine uses no slot numbers without it")
	}
	if first < 0 || first > MaxSlot {
		return nil, errs.Invalidf("slices.first", "use a slot number from 0 to %d", MaxSlot)
	}
	if maxSlots > 0 && first+maxSlots-1 > MaxSlot {
		return nil, errs.Invalidf("slices.max", "the slots run past %d, lower first or max", MaxSlot)
	}
	f.Slices = Slices{Noun: raw.Slices.Noun, Note: raw.Slices.Note, First: first, Max: maxSlots}

	f.Actions = map[string]Action{}
	for _, n := range slices.Sorted(maps.Keys(raw.Actions)) {
		ra := raw.Actions[n]
		field := "actions." + n
		if !slices.Contains(requiredActions, n) && !slices.Contains(optionalActions, n) {
			return nil, errs.Invalidf("actions", "%s is not an action this stackr knows", strconv.Quote(n))
		}
		a, err := checkCommand(field, ra.Script, ra.Command)
		if err != nil {
			return nil, err
		}
		a.Timeout = 30 * time.Second
		if n == "ready" || n == "observe" {
			a.Timeout = 5 * time.Second
		}
		if ra.Timeout != nil {
			if *ra.Timeout < 1 || *ra.Timeout > 60 {
				return nil, errs.Invalidf(field+".timeout", "use a number of seconds from 1 to 60")
			}
			a.Timeout = time.Duration(*ra.Timeout) * time.Second
		}
		if ra.Secrets != "" {
			if n != "grant_ensure" {
				return nil, errs.Invalidf(field+".secrets", "only grant_ensure gets the password, so this action has nothing to deliver")
			}
			switch ra.Secrets {
			case "env":
			case "stdin":
				a.SecretsOnStdin = true
			default:
				return nil, errs.Invalidf(field+".secrets", "use env or stdin")
			}
		}
		f.Actions[n] = a
	}
	for _, r := range requiredActions {
		if _, ok := f.Actions[r]; !ok {
			return nil, errs.Invalidf("actions", "the action %s is required", r)
		}
	}

	if len(raw.Outputs) == 0 {
		return nil, errs.Invalidf("outputs", "list at least one output, such as url")
	}
	f.Outputs = map[string]string{}
	for _, n := range slices.Sorted(maps.Keys(raw.Outputs)) {
		field := "outputs." + n
		if !outputRe.MatchString(n) {
			return nil, errs.Invalidf("outputs", "%s is not a valid output name, use lower case letters, digits and underscores", strconv.Quote(n))
		}
		v := raw.Outputs[n].Value
		if err := checkLine(field+".value", v, 1000, true); err != nil {
			return nil, err
		}
		if err := checkTemplate(field+".value", v, f.Slices.Max > 0); err != nil {
			return nil, err
		}
		f.Outputs[n] = v
	}
	return f, nil
}

// checkCommand takes the one of script or command that an action or start
// gives.
func checkCommand(field, script string, argv []string) (Action, error) {
	if (script == "") == (len(argv) == 0) {
		return Action{}, errs.Invalidf(field, "give exactly one of script or command")
	}
	if script != "" {
		if strings.TrimSpace(script) == "" {
			return Action{}, errs.Invalidf(field+".script", "the script is empty")
		}
		for _, r := range script {
			if r == '\r' {
				return Action{}, errs.Invalidf(field+".script", "this has a carriage return, write a line break instead")
			}
			if !unicode.IsPrint(r) && r != '\n' && r != '\t' {
				return Action{}, errs.Invalidf(field+".script", "this has a character that is not printable")
			}
		}
		return Action{Script: script}, nil
	}
	for i, w := range argv {
		if err := checkLine(fmt.Sprintf("%s.command[%d]", field, i), w, 1000, true); err != nil {
			return Action{}, err
		}
	}
	return Action{Command: slices.Clone(argv)}, nil
}

// checkLine checks a one-line text value: required or not, length, printable.
func checkLine(field, v string, limit int, required bool) error {
	if strings.TrimSpace(v) == "" {
		if required {
			return errs.Invalidf(field, "this is required")
		}
		if v != "" {
			return errs.Invalidf(field, "this is only spaces")
		}
		return nil
	}
	if utf8.RuneCountInString(v) > limit {
		return errs.Invalidf(field, "this is longer than %d characters", limit)
	}
	for _, r := range v {
		if !unicode.IsPrint(r) {
			return errs.Invalidf(field, "this has a character that is not printable")
		}
	}
	return nil
}

// checkTemplate refuses an output template with a { that is not closed, a }
// with no { before it, or a placeholder that is not one of placeholders.
// {slot} needs slot numbers, which is max in slices. {slice} is always allowed.
func checkTemplate(field, v string, slots bool) error {
	for i := 0; i < len(v); i++ {
		switch v[i] {
		case '}':
			return errs.Invalidf(field, "a } has no { before it")
		case '{':
			j := strings.IndexAny(v[i+1:], "{}")
			if j < 0 || v[i+1+j] == '{' {
				return errs.Invalidf(field, "a { is not closed by a }")
			}
			ph := v[i+1 : i+1+j]
			if !slices.Contains(placeholders, ph) {
				return errs.Invalidf(field, "{%s} is not a placeholder, use one of {user} {password} {host} {port} {slot} {slice}", ph)
			}
			if ph == "slot" && !slots {
				return errs.Invalidf(field, "{slot} needs slot numbers, so set max in slices")
			}
			i += j + 1
		}
	}
	return nil
}

// yamlErr turns a parser error into a sentence that never echoes file text.
func yamlErr(err error) error {
	s := err.Error()
	if m := notFoundRe.FindStringSubmatch(s); m != nil {
		return errs.Invalidf(show(m[2]), "this key is not known to this version of stackr (line %s), remove it", m[1])
	}
	var te *yaml.TypeError
	if errors.As(err, &te) {
		for _, e := range te.Errors {
			if m := dupKeyRe.FindStringSubmatch(e); m != nil {
				return errs.Invalidf("", "the key %s is there twice, at lines %s and %s", show(m[2]), m[3], m[1])
			}
		}
	}
	if m := lineRe.FindStringSubmatch(s); m != nil {
		return errs.Invalidf("", "the YAML is wrong or a value has the wrong type near line %s", m[1])
	}
	if strings.Contains(s, "unknown anchor") {
		return errs.Invalidf("", "the YAML is wrong: an alias (*name) has no anchor (&name) before it")
	}
	if strings.Contains(s, "cannot decode") {
		return errs.Invalidf("", "the YAML is wrong: a value has the wrong type")
	}
	return errs.Invalidf("", "the YAML is wrong")
}

// show makes untrusted text safe to put in a message: printable, short, quoted.
func show(s string) string {
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n == 40 {
			b.WriteString("...")
			break
		}
		if unicode.IsPrint(r) {
			b.WriteRune(r)
		} else {
			b.WriteRune('?')
		}
		n++
	}
	return strconv.Quote(b.String())
}

// sameAction compares what runs and how long it may take. Secret delivery is
// reported on its own line, so it is left out here.
func sameAction(a, b Action) bool {
	return a.Script == b.Script && slices.Equal(a.Command, b.Command) && a.Timeout == b.Timeout
}

func delivery(a Action) string {
	if a.SecretsOnStdin {
		return "stdin"
	}
	return "env"
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// sortedKeys is the keys of both maps, once each, in order.
func sortedKeys[V any](a, b map[string]V) []string {
	seen := map[string]bool{}
	for k := range a {
		seen[k] = true
	}
	for k := range b {
		seen[k] = true
	}
	return slices.Sorted(maps.Keys(seen))
}

// argvSecret reports whether a script words the password into an external
// command's arguments. Quoted text is masked first, so a single-quoted
// "$PASSWORD" is not a reference. Command substitutions are checked as scripts
// of their own, and one that mentions the password stands for it in the line
// around it.
func argvSecret(script string) bool {
	str := substitutions(maskQuoted(script))
	for {
		i := strings.Index(str, "$(")
		if i < 0 {
			break
		}
		j := closeParen(str, i+1)
		body := str[i+2 : j]
		if argvSecret(body) {
			return true
		}
		word := " x "
		if secretRef.MatchString(body) {
			word = " $PASSWORD "
		}
		str = str[:i] + word + str[min(j+1, len(str)):]
	}
	str = strings.NewReplacer("&&", "\n", "||", "\n", "|", "\n", ";", "\n", "&>", "> ", ">&", "> ", "&", "\n", "(", "\n", ")", "\n").Replace(str)
	for _, line := range strings.Split(str, "\n") {
		if simpleSecret(strings.Fields(line)) {
			return true
		}
	}
	return false
}

// substitutions rewrites `...` as $(...), so one form is left to handle.
// Backticks do not nest, so they pair up in order.
func substitutions(s string) string {
	var b strings.Builder
	open := false
	for i := 0; i < len(s); i++ {
		if s[i] != '`' {
			b.WriteByte(s[i])
			continue
		}
		if open {
			b.WriteByte(')')
		} else {
			b.WriteString("$(")
		}
		open = !open
	}
	return b.String()
}

// maskQuoted replaces single-quoted text and escaped characters with x, so
// separators and $ inside them read as plain text.
func maskQuoted(s string) string {
	b := []byte(s)
	inSingle := false
	for i := 0; i < len(b); i++ {
		switch {
		case inSingle:
			if b[i] == '\'' {
				inSingle = false
			} else {
				b[i] = 'x'
			}
		case b[i] == '\\' && i+1 < len(b):
			b[i], b[i+1] = 'x', 'x'
			i++
		case b[i] == '\'':
			inSingle = true
		}
	}
	return string(b)
}

// closeParen is the index of the ) that closes the ( at open, or len(s).
func closeParen(s string, open int) int {
	depth := 0
	for k := open; k < len(s); k++ {
		switch s[k] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return k
			}
		}
	}
	return len(s)
}

// simpleSecret skips redirections, assignments and keywords to find the command
// words, then asks whether that command is external and a word names the password.
func simpleSecret(words []string) bool {
	for len(words) > 0 {
		w := words[0]
		switch {
		case strings.HasSuffix(w, ">"), strings.HasSuffix(w, "<"):
			words = words[min(2, len(words)):]
		case strings.HasPrefix(w, ">"), strings.HasPrefix(w, "<"), assignment.MatchString(w), slices.Contains(keywords, w):
			words = words[1:]
		default:
			if slices.Contains(builtins, strings.Trim(w, `"'`)) {
				return false
			}
			for _, x := range words {
				if secretRef.MatchString(x) {
					return true
				}
			}
			return false
		}
	}
	return false
}
