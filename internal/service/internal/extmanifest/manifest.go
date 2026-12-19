// Package extmanifest reads and checks the connector-manifest.yml of an
// outside connector. The manifest is untrusted input from an image somebody
// else built: it is size capped, parsed strictly, and every value is checked
// before anything else sees it.
package extmanifest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"go.yaml.in/yaml/v3"

	"github.com/FyrmForge/stackr/internal/service/internal/registry"
)

const (
	// LabelKey is the image label the manifest text is stored in.
	LabelKey = "dev.stackr.connector.manifest"
	// MaxSize is the most bytes of manifest stackr parses.
	MaxSize = 64 << 10
	// Contract is the connector contract for the legacy runtime.
	Contract = 1
	// LifecycleContract requires a runtime that implements lifecycle stages.
	LifecycleContract = 2
	// DefaultPort is run.port when the manifest leaves it out.
	DefaultPort = 8080
)

// Field types a setup field may have.
const (
	TypeText      = "text"
	TypeSecret    = "secret"
	TypeMultiline = "multiline"
	TypeNumber    = "number"
	TypeSwitch    = "switch"
	TypeChoice    = "choice"
)

var fieldTypes = []string{TypeText, TypeSecret, TypeMultiline, TypeNumber, TypeSwitch, TypeChoice}

// Manifest is a checked connector-manifest.yml. Only Parse and Read make one.
type Manifest struct {
	Contract    int             `yaml:"contract"`
	Name        string          `yaml:"name"`
	Label       string          `yaml:"label"`
	Hint        string          `yaml:"hint"`
	Version     string          `yaml:"version"`
	Setup       []Step          `yaml:"setup"`
	Jobs        []string        `yaml:"jobs"`
	TileIngress []TileIngress   `yaml:"tile_ingress"`
	Permissions []PermissionAsk `yaml:"permissions"`
	Network     []NetworkAsk    `yaml:"network"`
	Run         Run             `yaml:"run"`
	Lifecycle   *Lifecycle      `yaml:"lifecycle,omitempty"`
	// Raw is the text Parse read, kept to store and parse again.
	Raw string `yaml:"-"`
}

// Step is one setup screen.
type Step struct {
	Title  string  `yaml:"title"`
	Hint   string  `yaml:"hint"`
	Fields []Field `yaml:"fields"`
}

// Field is one value a setup step asks for.
type Field struct {
	Name     string   `yaml:"name"`
	Label    string   `yaml:"label"`
	Hint     string   `yaml:"hint"`
	Type     string   `yaml:"type"`
	Required bool     `yaml:"required"`
	Lowest   *float64 `yaml:"lowest"`
	Highest  *float64 `yaml:"highest"`
	Choices  []string `yaml:"choices"`
}

// TileIngress is one way of putting a tile on the internet the connector offers.
type TileIngress struct {
	Name          string            `yaml:"name"`
	Label         string            `yaml:"label"`
	Hint          string            `yaml:"hint"`
	NeedsPublicIP bool              `yaml:"needs_public_ip"`
	MaxDepth      int               `yaml:"max_depth"`
	RecordOptions map[string]string `yaml:"record_options"`
	Hops          []Hop             `yaml:"hops"`
}

// Hop is one stop between a visitor and the tile, for the picture.
type Hop struct {
	Label string `yaml:"label"`
	Where string `yaml:"where"` // "outside" or "node"
}

// PermissionAsk is a permission the connector asks for, with its reason.
type PermissionAsk struct {
	Name   string `yaml:"name"`
	Reason string `yaml:"reason"`
}

// NetworkAsk is one network right the connector asks for. Only Out is
// accepted today; the other three are read so they can be refused by name.
type NetworkAsk struct {
	Out        string `yaml:"out"`
	PrivateOut string `yaml:"private_out"`
	WebIn      string `yaml:"web_in"`
	PortIn     string `yaml:"port_in"`
	Reason     string `yaml:"reason"`
}

// Run is how the container is run.
type Run struct {
	Port       int     `yaml:"port"`
	MemoryMB   int     `yaml:"memory_mb"`
	CPU        float64 `yaml:"cpu"`
	LimitsNote string  `yaml:"limits_note"`
}

// Refusal is a manifest that is not accepted. Msg is one plain sentence a
// connector author can act on; Key is the manifest key it is about, as a path
// like permissions[1].name.
type Refusal struct {
	Key string
	Msg string
}

func (r *Refusal) Error() string { return r.Msg }

func refuse(key, format string, a ...any) error {
	return &Refusal{Key: key, Msg: key + ": " + fmt.Sprintf(format, a...)}
}

var topKeys = []string{"contract", "name", "label", "hint", "version", "setup", "jobs", "tile_ingress", "permissions", "network", "run", "lifecycle"}

var (
	nameRe    = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)
	ingressRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	fieldRe   = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	versionRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`)
	hostRe    = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)
	digestRe  = regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)
	lineRe    = regexp.MustCompile(`line (\d+)`)
	notFound  = regexp.MustCompile(`line (\d+): field (\S+) not found`)
)

// NormalLabel is a label as compared with the labels of built in kinds: lower
// case, trimmed, runs of spaces made one.
func NormalLabel(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

// Parse checks manifest text. builtin says whether a name, or a label made by
// NormalLabel, belongs to a kind that is part of stackr, which a connector may
// not take.
func Parse(data []byte, builtin func(name string) bool) (*Manifest, error) {
	return parse(data, builtin, false)
}

// ParseWithLifecycle accepts both legacy manifests and the lifecycle contract.
// Callers must be able to enforce the lifecycle declared by contract 2.
func ParseWithLifecycle(data []byte, builtin func(name string) bool) (*Manifest, error) {
	return parse(data, builtin, true)
}

func parse(data []byte, builtin func(string) bool, supportsLifecycle bool) (*Manifest, error) {
	if len(data) > MaxSize {
		return nil, refuse("manifest", "the manifest is larger than %d KB", MaxSize>>10)
	}
	hasLifecycle, err := checkTopKeys(data)
	if err != nil {
		return nil, err
	}
	var m Manifest
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&m); err != nil {
		return nil, yamlErr(err)
	}
	if err := dec.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return nil, refuse("manifest", "the manifest holds more than one YAML document")
	}
	if err := checkContract(&m, hasLifecycle, supportsLifecycle); err != nil {
		return nil, err
	}
	if err := check(&m, builtin); err != nil {
		return nil, err
	}
	m.Raw = string(data)
	return &m, nil
}

// checkTopKeys reports whether lifecycle is declared, including a null value.
func checkTopKeys(data []byte) (bool, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return false, yamlErr(err)
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return false, refuse("manifest", "the manifest must be a YAML mapping of keys such as contract and name")
	}
	seen := map[string]bool{}
	c := doc.Content[0].Content
	for i := 0; i+1 < len(c); i += 2 {
		k := c[i].Value
		if !contains(topKeys, k) {
			return false, refuse(show(k), "this key is not known to this version of stackr, remove it or use a newer stackr")
		}
		if seen[k] {
			return false, refuse(k, "this key is given twice")
		}
		seen[k] = true
	}
	return seen["lifecycle"], nil
}

// yamlErr turns a parser error into a sentence that never echoes manifest text.
func yamlErr(err error) error {
	var refusal *Refusal
	if errors.As(err, &refusal) {
		return refusal
	}
	s := err.Error()
	if m := notFound.FindStringSubmatch(s); m != nil {
		return refuse(show(m[2]), "this key is not known to this version of stackr (line %s), remove it or use a newer stackr", m[1])
	}
	if m := lineRe.FindStringSubmatch(s); m != nil {
		return refuse("manifest", "the YAML is wrong or a value has the wrong type near line %s", m[1])
	}
	return refuse("manifest", "the YAML is wrong")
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

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// text checks a display string: required or not, length, no control characters.
func text(key, v string, max int, required bool) error {
	if v == "" {
		if required {
			return refuse(key, "this is required")
		}
		return nil
	}
	if len([]rune(v)) > max {
		return refuse(key, "this is longer than %d characters", max)
	}
	for _, r := range v {
		if !unicode.IsPrint(r) {
			return refuse(key, "this has a character that is not printable")
		}
	}
	return nil
}

func checkContract(m *Manifest, hasLifecycle, supportsLifecycle bool) error {
	switch {
	case m.Contract == Contract:
		if hasLifecycle {
			return refuse("lifecycle", "this declaration requires contract: %d", LifecycleContract)
		}
	case m.Contract == LifecycleContract && supportsLifecycle:
		if m.Lifecycle == nil {
			return refuse("lifecycle", "this declaration is required by contract: %d", LifecycleContract)
		}
	case supportsLifecycle:
		return refuse("contract", "use contract: %d or contract: %d", Contract, LifecycleContract)
	default:
		return refuse("contract", "this stackr serves contract %d only, so the manifest must say contract: %d", Contract, Contract)
	}
	return nil
}

func check(m *Manifest, builtin func(string) bool) error {
	if !nameRe.MatchString(m.Name) {
		return refuse("name", "use 1 to 32 lower case letters, digits and dashes, not starting or ending with a dash")
	}
	if builtin != nil && builtin(m.Name) {
		return refuse("name", "%s is the name of a kind built into stackr, pick another", m.Name)
	}
	if err := text("label", m.Label, 40, true); err != nil {
		return err
	}
	if builtin != nil && builtin(NormalLabel(m.Label)) {
		return refuse("label", "%s is the label of a kind built into stackr, pick another", show(m.Label))
	}
	if err := text("hint", m.Hint, 200, false); err != nil {
		return err
	}
	if !versionRe.MatchString(m.Version) {
		return refuse("version", "give a version of up to 64 letters, digits and . _ + - characters, such as 1.4.0")
	}
	if err := checkSetup(m.Setup); err != nil {
		return err
	}
	if err := checkJobs(m); err != nil {
		return err
	}
	if err := checkPermissions(m.Permissions); err != nil {
		return err
	}
	if err := checkNetwork(m.Network); err != nil {
		return err
	}
	if m.Lifecycle != nil {
		if len(m.Network) != 0 {
			return refuse("network", "host lists are supported only by contract 1; contract 2 public internet access requires explicit stage approval")
		}
		if err := checkLifecycle(m.Lifecycle); err != nil {
			return err
		}
	}
	return checkRun(&m.Run)
}

func checkSetup(steps []Step) error {
	if len(steps) == 0 {
		return refuse("setup", "list at least one setup step")
	}
	if len(steps) > 10 {
		return refuse("setup", "list at most 10 setup steps")
	}
	names := map[string]bool{}
	for i, s := range steps {
		k := fmt.Sprintf("setup[%d]", i)
		if err := text(k+".title", s.Title, 60, true); err != nil {
			return err
		}
		if err := text(k+".hint", s.Hint, 300, false); err != nil {
			return err
		}
		if len(s.Fields) > 20 {
			return refuse(k+".fields", "list at most 20 fields in a step")
		}
		for j, f := range s.Fields {
			fk := fmt.Sprintf("%s.fields[%d]", k, j)
			if !fieldRe.MatchString(f.Name) {
				return refuse(fk+".name", "use a lower case letter then up to 31 lower case letters, digits and underscores")
			}
			if names[f.Name] {
				return refuse(fk+".name", "another field already uses this name")
			}
			names[f.Name] = true
			if err := checkField(fk, f); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkField(k string, f Field) error {
	if err := text(k+".label", f.Label, 60, true); err != nil {
		return err
	}
	if err := text(k+".hint", f.Hint, 300, false); err != nil {
		return err
	}
	if !contains(fieldTypes, f.Type) {
		return refuse(k+".type", "use one of %s, or use a newer stackr", strings.Join(fieldTypes, ", "))
	}
	if f.Type != TypeNumber && (f.Lowest != nil || f.Highest != nil) {
		return refuse(k, "lowest and highest are for number fields only")
	}
	for _, p := range []*float64{f.Lowest, f.Highest} {
		if p != nil && (math.IsNaN(*p) || math.IsInf(*p, 0)) {
			return refuse(k, "lowest and highest must be plain numbers")
		}
	}
	if f.Lowest != nil && f.Highest != nil && *f.Lowest > *f.Highest {
		return refuse(k+".lowest", "this is above highest")
	}
	if f.Type != TypeChoice {
		if len(f.Choices) > 0 {
			return refuse(k+".choices", "choices are for choice fields only")
		}
		return nil
	}
	if len(f.Choices) == 0 || len(f.Choices) > 50 {
		return refuse(k+".choices", "list 1 to 50 choices")
	}
	seen := map[string]bool{}
	for i, c := range f.Choices {
		ck := fmt.Sprintf("%s.choices[%d]", k, i)
		if err := text(ck, c, 100, true); err != nil {
			return err
		}
		if seen[c] {
			return refuse(ck, "this choice is listed twice")
		}
		seen[c] = true
	}
	return nil
}

func checkJobs(m *Manifest) error {
	if len(m.Jobs) == 0 {
		return refuse("jobs", "list at least one job")
	}
	for i, j := range m.Jobs {
		if !jobKnown(j) {
			return refuse(fmt.Sprintf("jobs[%d]", i), "%s is not a job this stackr knows, or use a newer stackr", show(j))
		}
		if contains(m.Jobs[:i], j) {
			return refuse(fmt.Sprintf("jobs[%d]", i), "this job is listed twice")
		}
	}
	has := contains(m.Jobs, "tile_ingress")
	if has && !contains(m.Jobs, "dns") {
		return refuse("jobs", "tile_ingress needs the dns job too")
	}
	if has && len(m.TileIngress) == 0 {
		return refuse("tile_ingress", "the tile_ingress job needs at least one entry")
	}
	if !has && len(m.TileIngress) > 0 {
		return refuse("tile_ingress", "entries need the tile_ingress job in jobs")
	}
	if len(m.TileIngress) > 10 {
		return refuse("tile_ingress", "list at most 10 entries")
	}
	names := map[string]bool{}
	for i, t := range m.TileIngress {
		k := fmt.Sprintf("tile_ingress[%d]", i)
		if !ingressRe.MatchString(t.Name) {
			return refuse(k+".name", "use a lower case letter then up to 31 lower case letters, digits and dashes")
		}
		if names[t.Name] {
			return refuse(k+".name", "another entry already uses this name")
		}
		names[t.Name] = true
		if err := text(k+".label", t.Label, 40, true); err != nil {
			return err
		}
		if err := text(k+".hint", t.Hint, 200, false); err != nil {
			return err
		}
		if t.MaxDepth < 0 || t.MaxDepth > 20 {
			return refuse(k+".max_depth", "use a number from 0 to 20, 0 meaning any depth")
		}
		if len(t.RecordOptions) > 10 {
			return refuse(k+".record_options", "list at most 10 options")
		}
		for ok, ov := range t.RecordOptions {
			if err := text(k+".record_options", ok, 64, true); err != nil {
				return err
			}
			if err := text(k+".record_options", ov, 64, false); err != nil {
				return err
			}
		}
		if len(t.Hops) > 6 {
			return refuse(k+".hops", "list at most 6 hops")
		}
		for h, hop := range t.Hops {
			hk := fmt.Sprintf("%s.hops[%d]", k, h)
			if err := text(hk+".label", hop.Label, 40, true); err != nil {
				return err
			}
			if hop.Where != "outside" && hop.Where != "node" {
				return refuse(hk+".where", "use outside or node")
			}
		}
	}
	return nil
}

func checkPermissions(l []PermissionAsk) error {
	if len(l) > 20 {
		return refuse("permissions", "list at most 20 permissions")
	}
	for i, p := range l {
		k := fmt.Sprintf("permissions[%d]", i)
		if _, ok := PermissionByName(p.Name); !ok {
			return refuse(k+".name", "%s is not a permission this stackr knows, or use a newer stackr", show(p.Name))
		}
		for _, q := range l[:i] {
			if q.Name == p.Name {
				return refuse(k+".name", "this permission is listed twice")
			}
		}
		if err := text(k+".reason", p.Reason, 200, true); err != nil {
			return refuse(k+".reason", "say in one sentence why the connector needs it")
		}
	}
	return nil
}

func checkNetwork(l []NetworkAsk) error {
	if len(l) > 10 {
		return refuse("network", "list at most 10 entries")
	}
	for i, n := range l {
		k := fmt.Sprintf("network[%d]", i)
		for _, other := range []struct{ key, v string }{{"private_out", n.PrivateOut}, {"web_in", n.WebIn}, {"port_in", n.PortIn}} {
			if other.v != "" {
				return refuse(k+"."+other.key, "this is not supported yet, only out to a host is")
			}
		}
		if n.Out == "" {
			return refuse(k+".out", "name the host the connector reaches, such as api.example.com")
		}
		if len(n.Out) > 253 || !hostRe.MatchString(n.Out) || net.ParseIP(n.Out) != nil {
			return refuse(k+".out", "give a lower case host name only, with no scheme, port or path")
		}
		if err := text(k+".reason", n.Reason, 200, true); err != nil {
			return refuse(k+".reason", "say in one sentence why the connector reaches it")
		}
	}
	return nil
}

func checkRun(r *Run) error {
	if r.Port == 0 {
		r.Port = DefaultPort
	}
	if r.Port < 1 || r.Port > 65535 {
		return refuse("run.port", "use a port from 1 to 65535")
	}
	if r.MemoryMB < 16 || r.MemoryMB > 4096 {
		return refuse("run.memory_mb", "set the starting memory from 16 to 4096 MB")
	}
	if math.IsNaN(r.CPU) || r.CPU < 0.05 || r.CPU > 8 {
		return refuse("run.cpu", "set the starting CPU from 0.05 to 8 cores")
	}
	return text("run.limits_note", r.LimitsNote, 200, false)
}

// Read gets the manifest of the image at ref from its registry. ref must pin
// a digest ("repo:tag@sha256:..."), so what is read is what will run. It
// fetches the image's manifest and config blob over HTTP only: nothing is
// pulled and nothing runs. user and pass are the registry login, "" for a
// public image; they are never put in an error.
func Read(ctx context.Context, ref, user, pass, arch string, builtin func(string) bool) (*Manifest, error) {
	return read(ctx, ref, user, pass, arch, builtin, false)
}

// ReadWithLifecycle reads a pinned image manifest for a lifecycle-aware runtime.
func ReadWithLifecycle(ctx context.Context, ref, user, pass, arch string, builtin func(string) bool) (*Manifest, error) {
	return read(ctx, ref, user, pass, arch, builtin, true)
}

func read(ctx context.Context, ref, user, pass, arch string, builtin func(string) bool, supportsLifecycle bool) (*Manifest, error) {
	if !digestRe.MatchString(ref) {
		return nil, refuse("image", "the image must be given by digest, such as name@sha256:...")
	}
	labels, err := registry.Labels(ctx, ref, user, pass, arch)
	if err != nil {
		if errors.Is(err, registry.ErrUnauthorized) {
			return nil, refuse("image", "the registry refused the login or the image is private")
		}
		if errors.Is(err, registry.ErrNotFound) {
			return nil, refuse("image", "the registry has no such image")
		}
		return nil, refuse("image", "the image could not be read from its registry")
	}
	// Docker gives a container its image's labels: stackr's own would make it
	// count as part of a tile or a replica
	for k := range labels {
		if strings.HasPrefix(k, "stackr.") {
			return nil, refuse("image", "the image sets a label that starts with stackr., which only stackr may set")
		}
	}
	v := labels[LabelKey]
	if v == "" {
		return nil, refuse("image", "the image has no %s label, so it is not a connector", LabelKey)
	}
	return parse([]byte(v), builtin, supportsLifecycle)
}
