// Package connectors is the contract every connector kind plugs into. A
// Kind says what it is called and how it is set up (Steps); New is one
// connection of it, whose JSON is the sealed settings blob of its row and
// whose methods are the capabilities the kind offers (DNS, GitSource).
// Features ask for a capability, never a kind.
//
// Kinds live in packages under this one and are registered in one file,
// connectors/all; nothing outside this tree imports a kind package
// (TestKindImports).
package connectors

import (
	"context"
	"errors"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/FyrmForge/hamr/pkg/email"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/libdns/libdns"
)

// Capabilities, as stored in connectors.capabilities.
const (
	CapDNS = "dns"
	CapGit = "git"
	// CapTileIngress: the connection offers ways for visitors to reach a
	// tile other than straight to the node (a proxy in front).
	CapTileIngress = "tile_ingress"
	// CapSendMail: the connection sends email (an SMTP server).
	CapSendMail = "send_mail"
)

// Capabilities a connection or kind may be asked about that are not stored
// on its row: the optional parts of the contract.
const (
	CapReplace  = "replace_dns"
	CapMail     = "mail_dns"
	CapFacts    = "domain_facts"
	CapValues   = "values"
	CapRedirect = "redirect"
	CapSettled  = "settled"
	CapInstall  = "install"
	CapAlt      = "alt"
	CapValidate = "validate"
)

// The panel routes the core owns. A provider reaches a connection on them.
const (
	// CallbackPath is the one route a redirect setup comes back to.
	CallbackPath = "/-/connectors/callback"
	// HookPath + a connection's id is where its provider delivers events.
	HookPath = "/hooks/connectors/"
)

// ReturnPath is where a provider sends the browser back to connection id
// of kind after a step on its own site (an install), with the state it
// was given.
func ReturnPath(kind, id string) string { return "/settings/" + kind + "/installed/" + id }

// Kind is one connector kind.
type Kind interface {
	Name() string  // the stored kind, the URL and CLI word: lower case
	Label() string // what the screens call it
	Hint() string  // its line in the add dialog's picker
	Steps() []Step // setup, in order
	New() Conn     // an empty connection, for Setup or the settings blob
}

// Conn is one connection of a kind.
type Conn interface {
	// Setup takes the form steps' values by field name and checks their
	// shape: every bad field an errs.Invalid on it, joined.
	Setup(values map[string]string) error
	// Name is the connection's name as listed.
	Name() string
}

// Step is one screen of a kind's setup: a form step (Intro, List, Fields,
// Note), or with Out set the redirect out to the provider and back through
// the core callback route (the Conn is a Redirector).
type Step struct {
	Title string `json:"title"`           // the stepper's word
	Intro string `json:"intro,omitempty"` // a line on top
	// Busy is the submit button's text while the form is sent; "" = the panel's.
	Busy string `json:"busy,omitempty"`
	// BusyNote is a sentence shown while the form is sent; "" = none.
	BusyNote string   `json:"busy_note,omitempty"`
	List     []string `json:"list,omitempty"` // numbered instructions
	Fields   []Field  `json:"fields,omitempty"`
	Note     string   `json:"note,omitempty"` // a line under the fields
	Out      bool     `json:"out,omitempty"`
	// Guides are numbered how-tos, each for one value of a choice field.
	Guides []Guide `json:"guides,omitempty"`
	// LinkLabel and LinkURL: a page at the provider the step needs, opened
	// in a new tab. "" = none.
	LinkLabel string `json:"link_label,omitempty"`
	LinkURL   string `json:"link_url,omitempty"`
}

// Field is one value a step asks for.
type Field struct {
	Name  string `json:"name"`
	Label string `json:"label"`
	Help  string `json:"help,omitempty"`
	// Secret: a password input, never prefilled, never sent back.
	Secret   bool `json:"secret,omitempty"`
	Optional bool `json:"optional,omitempty"`
	// Prefill is a fact the core fills in: the form starts with it and an
	// empty value on add takes it. "" = none.
	Prefill string `json:"prefill,omitempty"`
	// Multiline: a text area (a pasted key).
	Multiline bool `json:"multiline,omitempty"`
	// Type is set by a kind whose fields are typed (an outside connector,
	// from its manifest): FieldText, FieldSecret, FieldMultiline,
	// FieldNumber, FieldSwitch or FieldChoice. "" is a built in kind's
	// field: Secret and Multiline say what it is and stackr checks nothing
	// before Setup. A typed field is also checked as required unless
	// Optional.
	Type string `json:"type,omitempty"`
	// Lowest and Highest bound a number; nil = no bound.
	Lowest  *float64 `json:"lowest,omitempty"`
	Highest *float64 `json:"highest,omitempty"`
	// Choices are the values a choice field may take.
	Choices []string `json:"choices,omitempty"`
	// ChoiceLabels names a choice by its value; a choice with none is
	// named by its value.
	ChoiceLabels map[string]string `json:"choice_labels,omitempty"`
	// Pattern is a regular expression a typed text value must match, and
	// Message what is said when it does not. "" = any.
	Pattern string `json:"pattern,omitempty"`
	Message string `json:"message,omitempty"`
	// NotPattern is what a value must not match; NotMessage is said when it does.
	NotPattern string `json:"not_pattern,omitempty"`
	NotMessage string `json:"not_message,omitempty"`
	// Lower: the value is trimmed and lower cased before it is checked and sent.
	Lower bool `json:"lower,omitempty"`
	// EditOnly: the field is on a saved connection's form, never on add.
	EditOnly bool `json:"edit_only,omitempty"`
	// When shows the field only while another field of the step holds a
	// value; nil = always. A hidden field's value is dropped on submit.
	When *When `json:"when,omitempty"`
	// Options is a list the core fills in as the field's choices: value
	// the id, label the name. "" = none.
	Options string `json:"options,omitempty"`
}

// When is true while the choice field Field holds Equals.
type When struct {
	Field  string `json:"field"`
	Equals string `json:"equals"`
}

// On is true when w holds for vals; a nil When always does.
func (w *When) On(vals map[string]string) bool { return w == nil || vals[w.Field] == w.Equals }

// Guide is a titled numbered list, then code blocks, shown while When holds.
// A line may hold {field|fallback}, see Fill.
type Guide struct {
	Title  string   `json:"title"`
	Steps  []string `json:"steps"`
	Code   []string `json:"code,omitempty"`
	When   *When    `json:"when,omitempty"`
	Closed bool     `json:"closed,omitempty"`
}

var placeholder = regexp.MustCompile(`\{([a-z][a-z0-9_]*)\|([^{}]*)\}`)

// Seg is a piece of a guide line: plain Text, or with Field set the
// placeholder {Field|Fallback}.
type Seg struct{ Text, Field, Fallback string }

// Segments cuts a guide line into its text and its placeholders, in order.
func Segments(line string) []Seg {
	var out []Seg
	at := 0
	for _, m := range placeholder.FindAllStringSubmatchIndex(line, -1) {
		if m[0] > at {
			out = append(out, Seg{Text: line[at:m[0]]})
		}
		out = append(out, Seg{Field: line[m[2]:m[3]], Fallback: line[m[4]:m[5]]})
		at = m[1]
	}
	if at < len(line) {
		out = append(out, Seg{Text: line[at:]})
	}
	return out
}

// Fill is line with each {field|fallback} made the trimmed value of that
// field in vals, or the fallback while it is empty.
func Fill(line string, vals map[string]string) string {
	return placeholder.ReplaceAllStringFunc(line, func(m string) string {
		p := placeholder.FindStringSubmatch(m)
		if v := strings.TrimSpace(vals[p[1]]); v != "" {
			return v
		}
		return p[2]
	})
}

// Prune empties the value of every field whose When is false, in order (a
// field hidden by a hidden field is hidden too), and returns the fields
// left showing. vals is changed in place.
func Prune(fs []Field, vals map[string]string) []Field {
	var shown []Field
	for _, f := range fs {
		if f.When.On(vals) {
			shown = append(shown, f)
		} else if _, ok := vals[f.Name]; ok {
			vals[f.Name] = ""
		}
	}
	return shown
}

// Field types.
const (
	FieldText      = "text"
	FieldSecret    = "secret"
	FieldMultiline = "multiline"
	FieldNumber    = "number"
	FieldSwitch    = "switch"
	FieldChoice    = "choice"
)

// Refused is whether v matches NotPattern: a secret pasted into the wrong box,
// which no screen may send back.
func (f Field) Refused(v string) bool {
	if f.NotPattern == "" {
		return false
	}
	ok, err := regexp.MatchString(f.NotPattern, strings.TrimSpace(v))
	return err == nil && ok
}

// Check is the refusal text for value v of a typed field, "" when it is
// fine. An untyped field is never refused here. A value of only spaces is
// empty. An empty optional value passes; an empty switch is off.
func (f Field) Check(v string) string {
	if f.Type == "" {
		return ""
	}
	v = strings.TrimSpace(v)
	if f.Lower {
		v = strings.ToLower(v)
	}
	if v == "" {
		if f.Optional || f.Type == FieldSwitch {
			return ""
		}
		return "Enter the " + inText(f.Label) + "."
	}
	if f.Pattern != "" && (f.Type == FieldText || f.Type == FieldMultiline) {
		if ok, err := regexp.MatchString(f.Pattern, v); err == nil && !ok {
			return f.Message
		}
	}
	if f.NotPattern != "" && (f.Type == FieldText || f.Type == FieldMultiline) {
		if ok, err := regexp.MatchString(f.NotPattern, v); err == nil && ok {
			return f.NotMessage
		}
	}
	switch f.Type {
	case FieldNumber:
		n, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		switch {
		case err != nil || math.IsNaN(n) || math.IsInf(n, 0):
			return "Enter a number."
		case f.Lowest != nil && n < *f.Lowest:
			return "Must be at least " + strconv.FormatFloat(*f.Lowest, 'f', -1, 64) + "."
		case f.Highest != nil && n > *f.Highest:
			return "Must be at most " + strconv.FormatFloat(*f.Highest, 'f', -1, 64) + "."
		}
	case FieldSwitch:
		if v != "true" && v != "false" {
			return "Must be on or off."
		}
	case FieldChoice:
		if !slices.Contains(f.Choices, v) {
			return "Pick one of the choices."
		}
	}
	return ""
}

// brands are words a label keeps the capital of in the middle of a sentence.
var brands = []string{"Headscale", "Tailscale", "Cloudflare", "Namecheap", "GitHub", "GitLab", "Docker"}

// inText is a label as it reads mid sentence: its first letter lower case,
// unless the first word is a brand or holds two capitals (OAuth, ID, SMTP).
func inText(label string) string {
	first, _, _ := strings.Cut(label, " ")
	caps := 0
	for _, r := range first {
		if unicode.IsUpper(r) {
			caps++
		}
	}
	if label == "" || caps > 1 || slices.Contains(brands, first) {
		return label
	}
	return strings.ToLower(label[:1]) + label[1:]
}

// Normalize trims and lower cases the value of each Lower field in vals, in
// place, so what is checked and sent is the same.
func Normalize(fs []Field, vals map[string]string) {
	for _, f := range fs {
		if v, ok := vals[f.Name]; ok && f.Lower {
			vals[f.Name] = strings.ToLower(strings.TrimSpace(v))
		}
	}
}

// CheckFields is every refusal of vals against fs, one errs.Invalid per
// field (joined), nil when all pass.
func CheckFields(fs []Field, vals map[string]string) error {
	var all []error
	for _, f := range fs {
		if m := f.Check(vals[f.Name]); m != "" {
			all = append(all, errs.Invalid{Field: f.Name, Msg: m})
		}
	}
	return errors.Join(all...)
}

// Prefills a Field may ask for.
const (
	// ServerIPv4 is the controller's public IPv4, the address a provider
	// sees stackr's calls come from.
	ServerIPv4 = "server_ipv4"
)

// Options a Field may ask for.
const (
	// FixedNodes is the nodes with a fixed public address: value the node
	// id, label the node's name.
	FixedNodes = "fixed_nodes"
)

// Outbound is a connection whose calls can leave through a node.
type Outbound interface {
	Through() string // node id, "" = this server
	CanChange() bool // the server's address can change: send the found address
	// UseDial makes the connection's calls dial with dial; nil = direct.
	UseDial(dial func(ctx context.Context, network, addr string) (net.Conn, error))
	UseSource(ip string) // the address the calls come from, "" = unknown
}

// OutboundOf is v as an Outbound, when it is one.
func OutboundOf(v any) (Outbound, bool) { o, ok := v.(Outbound); return o, ok }

// CallerRefused is a provider refusing calls from the address they came
// from (an API allow list). It is errs.ErrRefused.
type CallerRefused struct{ Provider string }

func (e CallerRefused) Error() string {
	return e.Provider + " does not take calls from this address. Send calls through a node with a fixed address, or turn on \"Allow API access from any IP\" in " + e.Provider + "."
}

// Is makes errors.Is(err, errs.ErrRefused) true.
func (e CallerRefused) Is(target error) bool { return target == errs.ErrRefused }

// DialRefusal is the dial's own refusal inside err: an errs.ErrRefused the
// HTTP client wrapped in a *url.Error (a node that is offline or refused
// the call). It comes back as it is, without the URL, for the caller to
// return unchanged; false when err holds none.
func DialRefusal(err error) (error, bool) {
	var ue *url.Error
	if errors.As(err, &ue) && errors.Is(ue.Err, errs.ErrRefused) {
		return ue.Err, true
	}
	return nil, false
}

// Alter is a kind with a second way to set up, a plain form (GitHub: an
// App made outside stackr). Its values go to the same Setup.
type Alter interface {
	Alt() Alt
}

// Alt is that second way: the link to it and its steps.
type Alt struct {
	Label string `json:"label"`
	Hint  string `json:"hint,omitempty"` // one line on who it is for
	Steps []Step `json:"steps"`
}

// Redirector is a connection whose setup leaves for the provider and comes
// back through the core callback route.
type Redirector interface {
	// Out is where the browser goes. back is the callback URL, state the
	// value it must come back with; id is the connection's id-to-be.
	Out(ctx context.Context, id, back, state string) (Out, error)
	// Back completes the connection from the callback's query.
	Back(ctx context.Context, q url.Values) error
}

// Settled is a redirect kind's connection that its Setup completed
// outright (the Alt form): it is saved without going out.
type Settled interface {
	Settled() bool
}

// Valuer is a connection that says its setup fields' values (secrets too,
// which the core never shows), so its credentials can be updated in
// place: a secret left empty keeps the stored one. A Redirector updates
// through its Alt form.
type Valuer interface {
	Values() map[string]string
}

// Installer is a connection installed on the provider's side once saved.
// Install is the page that installs or manages it; state comes back with
// the browser to ReturnPath.
type Installer interface {
	Install(state string) string
}

// Out sends the browser to URL: a GET, or with Method POST a form posting
// Values (GitHub's manifest flow).
type Out struct {
	Method string
	URL    string
	Values map[string]string
}

// Zone is a domain on a DNS account. OurDNS: the provider serves its DNS;
// false is "DNS elsewhere".
type Zone struct {
	Name   string
	OurDNS bool
}

// DNS is the DNS capability: one provider account. Record names are
// relative to the zone, libdns style; TakeOver points the zone at the
// provider's own DNS. A refusal comes back explained: an errs.Invalid on
// the field at fault, or an errs.Refused naming the cause.
type DNS interface {
	Zones(ctx context.Context) ([]Zone, error)
	Get(ctx context.Context, zone string) ([]libdns.Record, error)
	Append(ctx context.Context, zone string, rs []libdns.Record) ([]libdns.Record, error)
	Set(ctx context.Context, zone string, rs []libdns.Record) ([]libdns.Record, error)
	Delete(ctx context.Context, zone string, rs []libdns.Record) ([]libdns.Record, error)
	TakeOver(ctx context.Context, zone string) error
}

// Ingress is one way visitors reach a tile through a connection: a proxy in
// front of the node, say. MaxDepth is the labels below the zone the
// provider's certificate covers, 0 = any.
type Ingress struct {
	Name, Label   string // "proxy", "Cloudflare proxy"
	Hint          string // one line under the choice
	NeedsPublicIP bool
	MaxDepth      int
	// Private: no public address record is written for a host on this
	// ingress (the manifest's public_records: false).
	Private bool
}

// TileIngress is a DNS connection that offers ingresses besides direct.
type TileIngress interface {
	Ingresses() []Ingress
	// RecordOptions is what a record of the ingress carries, e.g. {"proxied": "true"}.
	RecordOptions(ingress string) map[string]string
	// Trusted is the address ranges the ingress's requests come from. The
	// ranges are valid even with an error.
	Trusted(ctx context.Context, ingress string) ([]netip.Prefix, error)
}

// OptRecord is a record with the provider options stackr set on it. It is a
// libdns.Record, so it travels through DNS unchanged.
// The field is not embedded: a field named RR would hide the RR method.
type OptRecord struct {
	Rec     libdns.RR
	Options map[string]string
}

// RR returns the record without the options.
func (r OptRecord) RR() libdns.RR { return r.Rec }

// Fact is one thing a connection reports about a domain. A Warning marks a
// problem.
type Fact struct {
	Label, Value       string
	Warning            string
	LinkLabel, LinkURL string
}

// DomainFacts is a connection that reports facts about a domain it holds.
type DomainFacts interface {
	DomainFacts(ctx context.Context, zone string) ([]Fact, error)
}

// MailDNS is a DNS account with a zone-wide mail setting that can drop MX
// records written through its API (Namecheap's Mail Settings). Without
// it, a zone takes MX records.
type MailDNS interface {
	// GetMail is Get, and why the zone takes no MX record: one sentence
	// for the user, "" when it does.
	GetMail(ctx context.Context, zone string) ([]libdns.Record, string, error)
}

// ReplaceDNS is a DNS account that can change a zone in one fresh read and
// one write: only the del records (name, type, value) go and the put ones
// are added, so a record someone added meanwhile stays and a failure leaves
// nothing half done. Without it a change is Appends and Deletes per name.
type ReplaceDNS interface {
	Replace(ctx context.Context, zone string, del, put []libdns.Record) error
}

// CheckedReplaceDNS validates the provider's final read before a zone rewrite.
type CheckedReplaceDNS interface {
	ReplaceChecked(context.Context, string, []libdns.Record, []libdns.Record, func([]libdns.Record) bool) error
}

func CheckedReplaceOf(v any) (CheckedReplaceDNS, bool) {
	return capOf[CheckedReplaceDNS](v, CapReplace)
}

// GitSource is the Git source capability: a git host account.
type GitSource interface {
	// Host is the host its repositories are on; a repository URL on it
	// is this account's to clone.
	Host() string
	// RepoURL is raw in the one stored spelling of a repository this
	// account serves (a short form or a URL); false when it is not one.
	RepoURL(raw string) (string, bool)
	// Repos is the repositories the account may read (the picker); none,
	// no error, while it is installed nowhere.
	Repos(ctx context.Context) ([]Repo, error)
	// Branches and YAMLFiles are a repository's, for the config picker.
	Branches(ctx context.Context, repo string) ([]string, error)
	YAMLFiles(ctx context.Context, repo, ref string) ([]string, error)
	// CloneEnv is the environment a fetch of repoURL authenticates with:
	// environment, never argv, so a token never lands in a process list.
	CloneEnv(ctx context.Context, repoURL string) ([]string, error)
	// Hook checks and decodes an event delivered to HookPath:
	// ErrBadSignature when it does not prove it is the provider's,
	// ErrBadPayload when it is not what it says. One nobody acts on is
	// the zero Event.
	Hook(ctx context.Context, header http.Header, body []byte) (Event, error)
	// SetHook points the provider's deliveries at url.
	SetHook(ctx context.Context, url string) error
}

// Hook's refusals: 401 and 400.
var (
	ErrBadSignature = errors.New("bad signature")
	ErrBadPayload   = errors.New("bad payload")
)

// Repo is a repository on a git account: FullName is owner/name, URL its
// stored spelling.
type Repo struct {
	FullName      string `json:"full_name"`
	URL           string `json:"url"`
	Private       bool   `json:"private"`
	DefaultBranch string `json:"default_branch"`
}

// Event is what a delivery reports: at most one of Push and PR.
type Event struct {
	Push *Push
	PR   *PullRequest
}

// Push is "repo X, branch Y, commit Z". Changed is every path it touched;
// nil when the provider did not say, which means anything may have changed.
type Push struct {
	Repo, Branch, Commit, Message, DefaultBranch string
	Changed                                      []string
	// Author is the head commit's author: name and login ("" = unknown).
	AuthorName, AuthorLogin string
}

// PullRequest is one opened, reopened, synchronize(d) or closed: Head at
// SHA onto Base. Fork: the head lives in another repository.
type PullRequest struct {
	Repo, Action    string
	Number          int
	Head, SHA, Base string
	Fork            bool
}

// Capable is a connection or kind that says itself which capabilities it
// offers, whatever its Go type has: Has(cap) is false for one it does not
// (an installed connector offers only what its manifest declared). Without
// it, the methods decide.
type Capable interface {
	Has(cap string) bool
}

// Lister is a kind that lists its own stored capabilities (CapDNS, CapGit,
// CapTileIngress), so Caps need not build a connection to find out.
type Lister interface {
	Capabilities() []string
}

// capOf is v as T when the type has the methods and, for a Capable v, it
// says it has cap.
func capOf[T any](v any, cap string) (T, bool) {
	t, ok := v.(T)
	if c, isC := v.(Capable); ok && isC && !c.Has(cap) {
		var zero T
		return zero, false
	}
	return t, ok
}

// One helper per capability: the way to ask a connection (or, for AlterOf,
// a kind) whether it offers it. Nothing outside this package asserts the
// interface itself.
func DNSOf(v any) (DNS, bool)                 { return capOf[DNS](v, CapDNS) }
func GitOf(v any) (GitSource, bool)           { return capOf[GitSource](v, CapGit) }
func TileIngressOf(v any) (TileIngress, bool) { return capOf[TileIngress](v, CapTileIngress) }
func ReplaceOf(v any) (ReplaceDNS, bool)      { return capOf[ReplaceDNS](v, CapReplace) }
func MailOf(v any) (MailDNS, bool)            { return capOf[MailDNS](v, CapMail) }
func FactsOf(v any) (DomainFacts, bool)       { return capOf[DomainFacts](v, CapFacts) }
func ValuerOf(v any) (Valuer, bool)           { return capOf[Valuer](v, CapValues) }
func RedirectorOf(v any) (Redirector, bool)   { return capOf[Redirector](v, CapRedirect) }
func SettledOf(v any) (Settled, bool)         { return capOf[Settled](v, CapSettled) }
func InstallerOf(v any) (Installer, bool)     { return capOf[Installer](v, CapInstall) }
func AlterOf(v any) (Alter, bool)             { return capOf[Alter](v, CapAlt) }
func ValidatorOf(v any) (Validator, bool)     { return capOf[Validator](v, CapValidate) }
func MailerOf(v any) (email.Sender, bool)     { return capOf[email.Sender](v, CapSendMail) }

// Validator is a connection that can say whether its saved credentials still
// work, apart from the check its capabilities make. An errs.Invalid answer
// names the fields at fault.
type Validator interface {
	Validate(ctx context.Context) error
}

// Caps is the capabilities k offers: what it lists itself, else the ones
// its connection has.
func Caps(k Kind) []string {
	if l, ok := k.(Lister); ok {
		return l.Capabilities()
	}
	var out []string
	c := k.New()
	if _, ok := DNSOf(c); ok {
		out = append(out, CapDNS)
	}
	if _, ok := GitOf(c); ok {
		out = append(out, CapGit)
	}
	if _, ok := TileIngressOf(c); ok {
		out = append(out, CapTileIngress)
	}
	if _, ok := MailerOf(c); ok {
		out = append(out, CapSendMail)
	}
	return out
}

// Redirects says whether k's setup leaves for the provider.
func Redirects(k Kind) bool {
	for _, s := range k.Steps() {
		if s.Out {
			_, ok := RedirectorOf(k.New())
			return ok
		}
	}
	return false
}
