// Package catalog reads a connector catalog: one YAML file, fetched over
// https, that names connectors and the images they ship in. It only points.
// Installing stays behind the install review.
package catalog

import (
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
	"golang.org/x/mod/semver"

	"github.com/FyrmForge/stackr/internal/service/internal/registry"
)

const (
	maxEntries  = 500
	maxVersions = 50
	// maxImage is the longest image reference. The install refuses longer
	// ones too: readImage in internal/service/extconn.go.
	maxImage = 300
	// maxKeys and maxDepth bound a file before it is decoded: decoding a
	// mapping is quadratic in its keys, and the nesting is walked recursively.
	maxKeys  = 64
	maxDepth = 32
)

var (
	nameRe   = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)
	digestRe = regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)
)

//go:embed default.yml
var defaultYAML []byte

// Refusal is a catalog or address that is not accepted. Msg is one plain
// sentence a reader can act on.
type Refusal struct {
	Msg string
}

func (r *Refusal) Error() string { return r.Msg }

func refuse(format string, a ...any) error {
	return &Refusal{Msg: fmt.Sprintf(format, a...)}
}

// Catalog is a checked list. Entries of kinds stackr does not know are kept
// with their kind, name and label only.
type Catalog struct {
	Name    string
	Entries []Entry
}

// Entry is one thing a catalog names. Only connector entries carry versions.
type Entry struct {
	Kind      string
	Name      string
	Label     string
	Hint      string
	Publisher string
	Source    string
	Versions  []Version
}

// Version is one image of an entry, pinned by digest.
type Version struct {
	Version  string
	Image    string
	Contract int
	Stackr   string
}

type rawConnector struct {
	Name      string       `yaml:"name"`
	Label     string       `yaml:"label"`
	Hint      string       `yaml:"hint"`
	Publisher string       `yaml:"publisher"`
	Source    string       `yaml:"source"`
	Versions  []rawVersion `yaml:"versions"`
}

type rawVersion struct {
	Version  string `yaml:"version"`
	Image    string `yaml:"image"`
	Contract int    `yaml:"contract"`
	Stackr   string `yaml:"stackr"`
}

var defaultCatalog = sync.OnceValue(func() *Catalog {
	c, err := Parse(defaultYAML)
	if err != nil {
		panic("catalog: built-in default.yml: " + err.Error())
	}
	return c
})

// Default is the list built into stackr, the same text as default.yml.
func Default() *Catalog { return defaultCatalog() }

// Parse checks catalog text against the reading rules.
func Parse(data []byte) (*Catalog, error) {
	var raw struct {
		Catalog any         `yaml:"catalog"`
		Name    string      `yaml:"name"`
		Entries []yaml.Node `yaml:"entries"`
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, refuse("This is not a catalog: the YAML is wrong.")
	}
	if err := checkNode(&doc, 0); err != nil {
		return nil, err
	}
	if doc.Kind != 0 {
		if err := doc.Decode(&raw); err != nil {
			return nil, refuse("This is not a catalog: the YAML is wrong.")
		}
	}
	if n, ok := raw.Catalog.(int); !ok || n != 1 {
		return nil, refuse(`This is not a catalog: it must start with "catalog: 1".`)
	}
	raw.Name = strings.TrimSpace(raw.Name)
	if n := utf8.RuneCountInString(raw.Name); n < 1 || n > 40 || !printable(raw.Name) {
		return nil, refuse("The catalog name must be 1 to 40 characters, with no control characters.")
	}
	if len(raw.Entries) > maxEntries {
		return nil, refuse("A catalog holds at most %d entries.", maxEntries)
	}
	type key struct{ kind, name string }
	seen := map[key]bool{}
	c := &Catalog{Name: raw.Name}
	for i := range raw.Entries {
		e, err := parseEntry(&raw.Entries[i], i+1)
		if err != nil {
			return nil, err
		}
		if seen[key{e.Kind, e.Name}] {
			return nil, refuse("Entry %s is listed twice.", shown(e.Name))
		}
		seen[key{e.Kind, e.Name}] = true
		c.Entries = append(c.Entries, e)
	}
	return c, nil
}

// checkNode walks the parsed file once. Aliases and merge keys are refused,
// and so is a mapping with more keys than a catalog needs, or nesting deeper
// than one holds.
func checkNode(n *yaml.Node, depth int) error {
	if depth > maxDepth {
		return refuse("This catalog nests too deep.")
	}
	switch n.Kind {
	case yaml.AliasNode:
		return refuse("This catalog uses YAML aliases, which are not read.")
	case yaml.MappingNode:
		if len(n.Content)/2 > maxKeys {
			return refuse("A mapping in this catalog has more than %d keys.", maxKeys)
		}
		for i := 0; i < len(n.Content); i += 2 {
			if n.Content[i].Value == "<<" {
				return refuse("This catalog uses YAML merge keys, which are not read.")
			}
		}
	}
	for _, c := range n.Content {
		if err := checkNode(c, depth+1); err != nil {
			return err
		}
	}
	return nil
}

func parseEntry(n *yaml.Node, idx int) (Entry, error) {
	if n.Kind != yaml.MappingNode {
		return Entry{}, refuse("Entry %d is not a mapping.", idx)
	}
	var head struct {
		Kind  string `yaml:"kind"`
		Name  string `yaml:"name"`
		Label string `yaml:"label"`
	}
	if err := n.Decode(&head); err != nil {
		return Entry{}, refuse("Entry %d: the kind, name or label has the wrong type.", idx)
	}
	if head.Kind == "" {
		return Entry{}, refuse("Entry %d has no kind.", idx)
	}
	if head.Name == "" {
		return Entry{}, refuse("Entry %d has no name.", idx)
	}
	if !printable(head.Kind + head.Name + head.Label) {
		return Entry{}, refuse("Entry %s has a control character.", shown(head.Name))
	}
	if head.Kind != "connector" {
		return Entry{Kind: head.Kind, Name: head.Name, Label: head.Label}, nil
	}
	var rc rawConnector
	if err := n.Decode(&rc); err != nil {
		return Entry{}, refuse("Entry %s: a value has the wrong type.", shown(head.Name))
	}
	return checkConnector(rc)
}

func checkConnector(rc rawConnector) (Entry, error) {
	entryErr := func(format string, a ...any) error {
		return refuse("Entry %s: "+format, append([]any{shown(rc.Name)}, a...)...)
	}
	if !nameRe.MatchString(rc.Name) {
		return Entry{}, entryErr("use 1 to 32 lower case letters, digits and dashes, not starting or ending with a dash.")
	}
	if !textLen(rc.Label, 1, 40) {
		return Entry{}, entryErr("the label must be 1 to 40 characters, with no control characters.")
	}
	if !textLen(rc.Hint, 0, 200) {
		return Entry{}, entryErr("the hint must be up to 200 characters, with no control characters.")
	}
	if !textLen(rc.Publisher, 1, 40) {
		return Entry{}, entryErr("the publisher must be 1 to 40 characters, with no control characters.")
	}
	if rc.Source != "" {
		if u, err := url.Parse(rc.Source); err != nil || u.Scheme != "https" {
			return Entry{}, entryErr("the source must be an https address or empty.")
		}
	}
	if n := len(rc.Versions); n < 1 || n > maxVersions {
		return Entry{}, entryErr("it needs 1 to %d versions.", maxVersions)
	}
	e := Entry{
		Kind: "connector", Name: rc.Name, Label: rc.Label, Hint: rc.Hint,
		Publisher: rc.Publisher, Source: rc.Source,
	}
	seen := map[string]bool{}
	for _, rv := range rc.Versions {
		v := sv(rv.Version)
		if !semver.IsValid(v) {
			return Entry{}, entryErr("version %s is not a version such as 1.0.0.", shown(rv.Version))
		}
		if seen[v] {
			return Entry{}, entryErr("version %s is listed twice.", shown(rv.Version))
		}
		seen[v] = true
		loc := digestRe.FindStringIndex(rv.Image)
		if loc == nil {
			return Entry{}, entryErr("version %s has no image digest.", shown(rv.Version))
		}
		if !printable(rv.Image) || len(rv.Image) > maxImage || !registry.ValidRef(rv.Image[:loc[0]]) {
			return Entry{}, entryErr("version %s has an image name stackr cannot read.", shown(rv.Version))
		}
		if rv.Contract < 1 {
			return Entry{}, entryErr("version %s needs a contract of 1 or more.", shown(rv.Version))
		}
		if _, err := parseRange(rv.Stackr); err != nil || !printable(rv.Stackr) {
			return Entry{}, entryErr("version %s has a stackr range that cannot be read.", shown(rv.Version))
		}
		e.Versions = append(e.Versions, Version(rv))
	}
	return e, nil
}

// Fits says whether a version runs on this stackr: its contract is one this
// build runs, and the running stackr is in its range. why is the reason
// shown when it does not fit.
func Fits(v Version, stackr string, maxContract int) (ok bool, why string) {
	if v.Contract < 1 || v.Contract > maxContract {
		return false, "Needs a newer stackr."
	}
	if !inRange(stackr, v.Stackr) {
		return false, "Needs stackr " + shown(strings.TrimSpace(v.Stackr)) + "."
	}
	return true, ""
}

// Best is the newest version that fits. When none fits it returns the newest
// version and why it does not fit. An entry with no versions gives ok false.
func (e Entry) Best(stackr string, maxContract int) (v Version, ok bool, why string) {
	if len(e.Versions) == 0 {
		return Version{}, false, ""
	}
	newest := e.Versions[0]
	var best Version
	for i, cand := range e.Versions {
		if i > 0 && Newer(cand.Version, newest.Version) {
			newest = cand
		}
		if fits, _ := Fits(cand, stackr, maxContract); fits && (!ok || Newer(cand.Version, best.Version)) {
			best, ok = cand, true
		}
	}
	if ok {
		return best, true, ""
	}
	_, why = Fits(newest, stackr, maxContract)
	return newest, false, why
}

// Newer is a strictly newer than b by semver. False when either is not one.
func Newer(a, b string) bool {
	a, b = sv(a), sv(b)
	return semver.IsValid(a) && semver.IsValid(b) && semver.Compare(a, b) > 0
}

// Repo is an image's repository without its tag and digest, written the way
// the registry reads it: acme/conn and docker.io/acme/conn are one repository.
func Repo(image string) string {
	name, _, _ := strings.Cut(image, "@")
	if host, repo, _, ok := registry.ParseRef(name); ok {
		return host + "/" + repo
	}
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		name = name[:i]
	}
	return name
}

// Digest is the digest of an image, "sha256:..." (empty when it has none).
func Digest(image string) string {
	if i := strings.Index(image, "@"); i >= 0 {
		return image[i+1:]
	}
	return ""
}

type comparator struct {
	op, ver string
}

var comparators = []string{">=", "<=", ">", "<", "="}

// parseRange reads a stackr range: comparators with a version, separated by
// spaces or commas. Empty is any version.
func parseRange(s string) ([]comparator, error) {
	var cs []comparator
	for _, tok := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || unicode.IsSpace(r) }) {
		var c comparator
		for _, op := range comparators {
			if strings.HasPrefix(tok, op) {
				c.op = op
				break
			}
		}
		if c.op == "" {
			return nil, errors.New("catalog: no comparator in range")
		}
		c.ver = sv(tok[len(c.op):])
		if !semver.IsValid(c.ver) {
			return nil, errors.New("catalog: range version is not semver")
		}
		cs = append(cs, c)
	}
	return cs, nil
}

func (c comparator) holds(v string) bool {
	n := semver.Compare(v, c.ver)
	switch c.op {
	case ">=":
		return n >= 0
	case ">":
		return n > 0
	case "<=":
		return n <= 0
	case "<":
		return n < 0
	}
	return n == 0
}

// inRange: a running version that is not one ("dev", a commit) fits every
// range, and a -dev.N suffix is dropped first.
func inRange(running, rng string) bool {
	cs, err := parseRange(rng)
	if err != nil {
		return false
	}
	v := running
	if i := strings.Index(v, "-dev."); i >= 0 {
		v = v[:i]
	}
	if !semver.IsValid(sv(v)) {
		return true
	}
	for _, c := range cs {
		if !c.holds(sv(v)) {
			return false
		}
	}
	return true
}

func sv(s string) string {
	if strings.HasPrefix(s, "v") {
		return s
	}
	return "v" + s
}

func printable(s string) bool {
	for _, r := range s {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

func textLen(s string, min, max int) bool {
	n := utf8.RuneCountInString(s)
	return n >= min && n <= max && printable(s)
}

// shown is a name as a message quotes it: at most 60 printable characters of
// the file. Control characters are dropped, so a message never carries an
// escape sequence to a terminal.
func shown(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, s)
	if r := []rune(s); len(r) > 60 {
		s = string(r[:60])
	}
	return s
}
