// Package connpanel is the connector screens' handlers, shared by the
// admin drawer (server connectors), the org drawer (the org's own), the
// canvas's create button and the setup wizards. The add dialog is drawn
// from the kind's declared steps; the settings dialog has the core's tabs
// (Connection, Used by) and one per capability section (DNS in dns.go, Git
// in git.go). A level mounts them under its own base and gates; Org says
// whose connectors a request reaches.
package connpanel

import (
	"context"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/FyrmForge/hamr/pkg/respond"
	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	comp "github.com/FyrmForge/stackr/internal/ui/components"
	"github.com/FyrmForge/stackr/internal/ui/connectors"
	dnsui "github.com/FyrmForge/stackr/internal/ui/dns"
	"github.com/FyrmForge/stackr/internal/web/render"
)

// Panel is one level. Base is where the add dialog's kind screens and a
// connector's settings hang, DNSBase the DNS section's actions; Back is
// the add dialog's kind picker (nil = opened straight on a kind); Refresh
// a GET whose answer holds the connectors list, fetched as a dialog
// closes; Return the page a redirect setup comes back to (nil = Refresh);
// Delete a connector's Remove (Action "" = none); Drawer, set, is where a
// row of a git connection opens instead of the settings dialog (the org's
// connector drawer).
type Panel struct {
	Orch    *service.Orchestrator
	Org     func(c *echo.Context) *string
	Base    func(c *echo.Context) string
	DNSBase func(c *echo.Context) string
	Back    func(c *echo.Context) string
	Refresh func(c *echo.Context) string
	Return  func(c *echo.Context) string
	Delete  func(c *echo.Context, conn service.Connector) comp.ConfirmView
	Drawer  func(c *echo.Context, conn service.Connector) string
	Live    func(c *echo.Context) string // the list's stream, ?was= the state it is in now (nil = Refresh + "/live", no mark)
	Only    string                       // the capability the level lists ("" = every connector)
	// CatalogsURL is the server's Catalogs settings section; the server level only.
	CatalogsURL string
	// CatalogsLive is the stream of that section's lists, without its mark;
	// the server level only.
	CatalogsLive string
}

// joinLive is what a Joining dialog watches: the list's stream and the GET that
// draws the dialog again. Taken before the join is read, so a join that ends
// in between still sends.
func (p Panel) joinLive(c *echo.Context) connectors.Live {
	stream := p.Refresh(c) + "/live"
	if p.Live != nil {
		stream = p.Live(c)
	}
	return connectors.Live{Stream: stream, Reload: p.Base(c) + "/tailscale"}
}

// Mount adds the kind screens under prefix (the level's base pattern),
// each kind behind add(kind) (nil = gate), and the settings dialog and its
// actions behind gate; MountDNS the DNS section. Remove is the level's to
// mount. A git connection's repo list is behind the git kinds' add gate:
// whoever may add one sees its Done screen, which lists them.
func (p Panel) Mount(g *echo.Group, prefix string, gate echo.MiddlewareFunc, add func(service.ConnectorKind) echo.MiddlewareFunc) {
	repos := gate
	if add != nil {
		for _, k := range p.Orch.ConnectorKinds() {
			if slices.Contains(k.Caps, service.CapGit) {
				repos = add(k)
			}
		}
	}
	kg := func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			if add != nil {
				// The org is not resolved yet here: the kind's own level is checked by form and add.
				if k, err := p.Orch.ConnectorKindOf(c.Param("kind")); err == nil {
					return add(k)(next)(c)
				}
			}
			return gate(next)(c)
		}
	}
	g.GET(prefix+"/new/:kind", p.form, kg)
	g.POST(prefix+"/new/:kind", p.add, kg)
	g.POST(prefix+"/new/:kind/validate/:field", p.validate, kg)
	g.GET(prefix+"/:connector/resume", p.resume, gate, p.Alive)
	g.POST(prefix+"/:connector/cancel", p.cancel, gate)
	g.GET(prefix+"/:connector/settings", p.Settings, gate, p.Alive)
	g.POST(prefix+"/:connector/check", p.check, gate, p.Alive)
	g.POST(prefix+"/:connector/test-mail", p.testMail, gate, p.Alive)
	g.POST(prefix+"/:connector/rename", p.rename, gate, p.Alive)
	g.POST(prefix+"/:connector/credentials", p.update, gate, p.Alive)
	p.mountGit(g, prefix, gate, repos)
}

// Kinds is the add dialog's picker entries for the registered kinds, those
// with capability cp ("" = every kind).
func (p Panel) Kinds(c *echo.Context, cp string) []connectors.Kind {
	var out []connectors.Kind
	for _, k := range p.Orch.ConnectorKindsFor(c.Request().Context(), p.Org(c), cp) {
		if cp == "" || slices.Contains(k.Caps, cp) {
			out = append(out, connectors.Kind{Name: k.Label, Hint: k.Hint, Installed: k.Installed(), URL: p.Base(c) + "/new/" + k.Name})
		}
	}
	return out
}

// KindsWith is the kinds with capability cp as the server level sees them:
// the git screens and the setup wizards count on it. An org's screen asks
// KindsFor, which holds that org's installed kinds too.
func (p Panel) KindsWith(ctx context.Context, cp string) []service.ConnectorKind {
	return p.kindsWith(p.Orch.ConnectorKindsFor(ctx, nil, cp), cp)
}

// KindsFor is the kinds with capability cp that this request's level may
// add.
func (p Panel) KindsFor(c *echo.Context, cp string) []service.ConnectorKind {
	return p.kindsWith(p.Orch.ConnectorKindsFor(c.Request().Context(), p.Org(c), cp), cp)
}

func (p Panel) kindsWith(ks []service.ConnectorKind, cp string) []service.ConnectorKind {
	var out []service.ConnectorKind
	for _, k := range ks {
		if slices.Contains(k.Caps, cp) {
			out = append(out, k)
		}
	}
	return out
}

func hasDNS(k service.ConnectorKind) bool { return slices.Contains(k.Caps, service.CapDNS) }

// formSteps is what the add dialog's form shows: the kind's steps up to
// its first redirect (the screen that sends the browser out), or its Alt
// form's.
func formSteps(k service.ConnectorKind, alt bool) []service.ConnectorStep {
	if alt && k.Alt != nil {
		return k.Alt.Steps
	}
	for i, s := range k.Steps {
		if s.Out {
			return k.Steps[:i+1]
		}
	}
	return k.Steps
}

// total is every step of k's setup: its own, then each capability's.
func total(k service.ConnectorKind, alt bool) int {
	n := len(k.Steps)
	if alt && k.Alt != nil {
		n = len(k.Alt.Steps)
	}
	if hasDNS(k) {
		n++
	}
	return n
}

// ret is where a redirect setup begun from this request comes back to: the
// page that opened the dialog (?return=, a panel path), else the level's.
func (p Panel) ret(c *echo.Context) string {
	if r := c.QueryParam("return"); r != "" {
		return r
	}
	if r := c.FormValue("return"); r != "" {
		return r
	}
	if p.Return != nil {
		return p.Return(c)
	}
	return p.Refresh(c)
}

// formValue is a field's posted value. A switch posts a hidden "false" and
// then its checkbox's "true", so the last one wins; the rest take the first.
func formValue(form url.Values, f service.ConnectorField) string {
	v := form[f.Name]
	switch {
	case len(v) == 0:
		return ""
	case f.Type == service.FieldSwitch:
		return v[len(v)-1]
	}
	return v[0]
}

// fieldsOf is a step's fields as inputs, vals in them (nil = each one's
// prefill); a secret is never filled. vals set without errs is a saved
// connection's form: its secrets are stored, shown as dots. A field with a
// fact to prefill and a value is read-only until the admin asks to type it.
// validate, set, is the add form's blur check of a field: its URL, then the
// field name.
func (p Panel) fieldsOf(c *echo.Context, fs []service.ConnectorField, vals, errs map[string]string, validate string) []connectors.Field {
	var out []connectors.Field
	eff := choiceDefaults(fs, vals)
	retype, _ := c.Get(retypeKey).(map[string]bool)
	focused := false
	for _, f := range fs {
		fv := comp.FieldView{
			Name: f.Name, Label: f.Label, Help: f.Help, Required: !f.Optional,
			Error: comp.GetError(errs, f.Name), Autocomplete: "off",
		}
		// after a refused submit the first field with an error takes focus, so it is in view
		if fv.Error != "" && !focused {
			fv.Autofocus, focused = true, true
		}
		cf := connectors.Field{Multiline: f.Multiline}
		switch f.Type {
		case service.FieldNumber:
			fv.Type, fv.Step = "number", "any"
			fv.Min, fv.Max = bound(f.Lowest), bound(f.Highest)
		case service.FieldSwitch:
			cf.Switch = true
		case service.FieldChoice:
			cf.Choices, cf.Labels = f.Choices, f.ChoiceLabels
			cf.Radio = len(f.Choices) <= maxRadios
		}
		switch {
		case f.Secret:
			// never sent back: after a failed save the admin types it again
			if !f.Multiline {
				fv.Type = "password"
			}
			cf.Retype = errs != nil && vals[f.Name] != "" || retype[f.Name]
		case vals == nil:
			fv.Value = p.Orch.ConnectorPrefill(c.Request().Context(), f)
		case f.Refused(vals[f.Name]):
			// refused as a secret in the wrong box: never sent back, whatever the type
		default:
			fv.Value = vals[f.Name]
		}
		if f.Type == service.FieldChoice {
			fv.Value = eff[f.Name]
		}
		fv.ValidateURL = blurURL(f, validate)
		fv.Optional = f.Type != "" && f.Optional && f.Type != service.FieldSwitch
		if f.Secret && vals != nil && errs == nil {
			cf.Stored, fv.Required = true, false
		}
		if cf.Retype && !cf.Stored {
			fv.Help = strings.TrimSpace(fv.Help + " Type it again.")
		}
		cf.Fixed = f.Prefill != "" && fv.Value != "" && fv.Error == ""
		if f.When != nil {
			cf.Control, cf.Equals, cf.Hidden = f.When.Field, f.When.Equals, !f.When.On(eff)
		}
		cf.FieldView = fv
		out = append(out, cf)
	}
	return out
}

// blurURL is where field f is checked as the admin leaves it; "" for none. A
// secret is never sent there: it is checked when the form is submitted.
func blurURL(f service.ConnectorField, validate string) string {
	if validate == "" || f.Type == "" || f.Secret || f.Multiline || f.Type == service.FieldSwitch || f.Type == service.FieldChoice {
		return ""
	}
	return validate + f.Name
}

// maxRadios is the most choices a choice field shows as radios; more are a select.
const maxRadios = 3

// choiceDefaults is vals with each required choice field that holds nothing
// set to its first choice, which its radios and select show picked. Never
// nil.
func choiceDefaults(fs []service.ConnectorField, vals map[string]string) map[string]string {
	eff := maps.Clone(vals)
	if eff == nil {
		eff = map[string]string{}
	}
	for _, f := range fs {
		if f.Type == service.FieldChoice && !f.Optional && eff[f.Name] == "" && len(f.Choices) > 0 {
			eff[f.Name] = f.Choices[0]
		}
	}
	service.DefaultControls(fs, eff)
	return eff
}

// addFields is the fields the add form shows: not the edit only ones.
func addFields(fs []service.ConnectorField) []service.ConnectorField {
	return slices.DeleteFunc(slices.Clone(fs), func(f service.ConnectorField) bool { return f.EditOnly })
}

// guidesOf is a step's how-tos; one with a condition shows while it holds.
// A {field|fallback} in a line is that field's value while it passes its own
// check, else the fallback.
func guidesOf(gs []service.ConnectorGuide, fs []service.ConnectorField, vals map[string]string) []connectors.Guide {
	eff := choiceDefaults(fs, vals)
	// a value that fails its own check is not put in a how-to: the fallback shows
	fill := maps.Clone(eff)
	for _, f := range fs {
		if f.Lower {
			fill[f.Name] = strings.ToLower(strings.TrimSpace(fill[f.Name]))
		}
		if f.Check(fill[f.Name]) != "" {
			delete(fill, f.Name)
		}
	}
	// **text** is bold in a step; the markers never reach Plain or the page
	line := func(l string, md bool) connectors.Line {
		out := connectors.Line{Plain: service.FillGuide(l, fill)}
		if md {
			out.Plain = service.FillGuide(strings.ReplaceAll(l, "**", ""), fill)
		}
		bold := false
		for _, sg := range service.GuideSegments(l) {
			if sg.Field == "" && md {
				for i, piece := range strings.Split(sg.Text, "**") {
					if i > 0 {
						bold = !bold
					}
					if piece != "" {
						out.Parts = append(out.Parts, connectors.Part{Text: piece, Bold: bold})
					}
				}
				continue
			}
			pt := connectors.Part{Text: sg.Text, Bold: bold}
			if sg.Field != "" {
				pt.Field, pt.Fallback = sg.Field, sg.Fallback
				pt.Value = service.FillGuide("{"+sg.Field+"|"+sg.Fallback+"}", fill)
				if i := slices.IndexFunc(fs, func(f service.ConnectorField) bool { return f.Name == sg.Field }); i >= 0 {
					pt.Pattern, pt.Lower = fs[i].Pattern, fs[i].Lower
				}
			}
			out.Parts = append(out.Parts, pt)
		}
		return out
	}
	var out []connectors.Guide
	for _, g := range gs {
		v := connectors.Guide{Title: g.Title, Closed: g.Closed}
		for _, l := range g.Steps {
			v.Steps = append(v.Steps, line(l, true))
		}
		for _, l := range g.Code {
			v.Code = append(v.Code, line(l, false))
		}
		if g.When != nil {
			v.Control, v.Equals, v.Hidden = g.When.Field, g.When.Equals, !g.When.On(eff)
		}
		out = append(out, v)
	}
	return out
}

// bound is a number field's limit as an input attribute, "" for none.
func bound(n *float64) string {
	if n == nil {
		return ""
	}
	return strconv.FormatFloat(*n, 'f', -1, 64)
}

// view is k's screens with vals in the fields (nil = each one's prefill)
// and the refusals in errs.
func (p Panel) view(c *echo.Context, k service.ConnectorKind, alt bool, vals, errs map[string]string) connectors.SetupView {
	post := p.Base(c) + "/new/" + k.Name
	v := connectors.SetupView{
		Post: post, Total: total(k, alt), Errors: errs, Connect: "Connect",
		Hidden: map[string]string{"return": p.ret(c)},
	}
	if k.Redirects && !alt {
		v.Connect = "Next"
	}
	if p.Back != nil {
		v.Back = p.Back(c)
	}
	back := "?return=" + url.QueryEscape(v.Hidden["return"])
	switch {
	case alt:
		v.Hidden["alt"] = "1"
		v.Back = post + back
	case k.Alt != nil:
		v.Alt, v.AltLabel, v.AltHint = post+back+"&alt=1", k.Alt.Label, k.Alt.Hint
	}
	if p.Org(c) == nil && !alt {
		live := p.joinLive(c)
		if t, err := p.Orch.TailscaleStatus(c.Request().Context(), middleware.Principal(c)); err == nil && t.Installed && k.Name == service.ConnectorKindName(t.InstallID) {
			v.Details = p.tsDetails(c, t.InstallID)
			if v.Joining = t.Joining; v.Joining {
				v.JoiningLive = live
			}
		}
	}
	for _, s := range formSteps(k, alt) {
		fs := addFields(s.Fields)
		v.Steps = append(v.Steps, connectors.Step{
			Title: s.Title, Intro: s.Intro, List: s.List, Note: s.Note, LinkLabel: s.LinkLabel, LinkURL: s.LinkURL, Busy: s.Busy, BusyNote: s.BusyNote,
			Fields: p.fieldsOf(c, fs, vals, errs, post+"/validate/"),
			Guides: guidesOf(s.Guides, fs, vals),
		})
	}
	return v
}

// outView is the screen that sends the browser to the provider for pending
// connection id; closing the dialog before the provider answered cancels it.
func (p Panel) outView(c *echo.Context, k service.ConnectorKind, id string, out service.ConnectorOut) *connectors.OutView {
	i := len(formSteps(k, false)) - 1
	return &connectors.OutView{
		Step: i + 1, Title: k.Steps[i].Title, Intro: k.Steps[i].Intro,
		Method: out.Method, URL: out.URL, Values: out.Values, Label: k.Label,
		Cancel: p.Base(c) + "/" + id + "/cancel",
	}
}

// GET <base>/:connector/resume: the screen that sends the browser to the
// provider again, for a setup that was left unfinished.
func (p Panel) resume(c *echo.Context) error {
	id := c.Param("connector")
	out, k, err := p.Orch.ResumeConnector(c.Request().Context(), p.Org(c), middleware.Principal(c).User.ID, id)
	if err != nil {
		return middleware.HTTPError(err)
	}
	v := connectors.SetupView{Total: total(k, false), Out: p.outView(c, k, id, out)}
	return respond.HTML(c, http.StatusOK, connectors.Modal(k.Label+" setup", p.Refresh(c), connectors.Setup(v)))
}

// POST <base>/:connector/cancel: drop a setup the provider never answered,
// then reload the page so the list is as it is.
func (p Panel) cancel(c *echo.Context) error {
	if err := p.Orch.CancelConnectorSetup(c.Request().Context(), p.Org(c), c.Param("connector")); err != nil {
		return middleware.HTTPError(err)
	}
	return respond.Redirect(c, p.Refresh(c))
}

// Open is the add dialog opened straight on kind (a wizard's, the canvas's).
func (p Panel) Open(c *echo.Context, k service.ConnectorKind) templ.Component {
	if d, err := p.Orch.ConnectorFormFor(c.Request().Context(), p.Org(c), k.Name); err == nil {
		k = d // with the node pick filled in
	}
	return connectors.Modal("Add a "+k.Label+" connector", p.Refresh(c), connectors.Setup(p.view(c, k, false, nil, nil)))
}

// GET <base>/new/<kind> (?alt=1 its second way, ?modal=1 a whole dialog,
// ?return= where a redirect setup comes back to): the kind's screens.
func (p Panel) form(c *echo.Context) error {
	k, err := p.Orch.ConnectorFormFor(c.Request().Context(), p.Org(c), c.Param("kind"))
	if err != nil {
		return middleware.HTTPError(err)
	}
	body := connectors.Setup(p.view(c, k, c.QueryParam("alt") != "", nil, nil))
	if c.QueryParam("modal") != "" {
		return respond.HTML(c, http.StatusOK, connectors.Modal("Add a "+k.Label+" connector", p.Refresh(c), body))
	}
	return respond.HTML(c, http.StatusOK, body)
}

// POST <base>/new/<kind> (the kind's fields, alt, return): check and save
// it, then its capability's screen; or for a redirect setup the screen
// that sends the browser to the provider. A refusal shows the screens
// again on the step with the first error, every value kept but a secret's.
func (p Panel) add(c *echo.Context) error {
	k, err := p.Orch.ConnectorFormFor(c.Request().Context(), p.Org(c), c.Param("kind"))
	if err != nil {
		return middleware.HTTPError(err)
	}
	form, err := c.FormValues()
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "bad form")
	}
	alt := form.Get("alt") != "" && k.Alt != nil
	vals := map[string]string{}
	for _, s := range formSteps(k, alt) {
		for _, f := range s.Fields {
			vals[f.Name] = formValue(form, f)
		}
	}
	// the save must outlive a reload or a closed dialog after the join
	ctx := applyCtx(c)
	add := service.ConnectorAdd{
		OrgID: p.Org(c), Kind: k.Name, Alt: alt, Values: vals,
		User: middleware.Principal(c).User.ID, Return: p.ret(c),
	}
	var a service.ConnectorAdded
	if p.Org(c) == nil {
		add.MemoryMB, add.CPU, err = limitsIn(form)
	}
	if err == nil {
		a, err = p.Orch.AddConnector(ctx, add)
	}
	if err == nil {
		live := p.joinLive(c) // the list as the save leaves it, before the join is read
		v := connectors.SetupView{Total: total(k, alt)}
		id := a.Connector.ID
		switch {
		case a.Out != nil:
			v.Out = p.outView(c, k, id, *a.Out)
		case p.Org(c) == nil && p.Orch.TailscaleBusyChip(ctx, id) != "":
			// saved, but the device is not up: the dialog says what the row says until it is
			v.Joining = true
			v.JoiningLive = live
		case hasDNS(k):
			v.Done = &connectors.DoneView{Step: v.Total, Title: dnsui.Title, Body: dnsui.Connected(id, p.DNSBase(c)+"/"+id+"/domains", k.Label)}
		case slices.Contains(k.Caps, service.CapGit):
			gv, err := p.gitView(c, a.Connector)
			if err != nil {
				return middleware.HTTPError(err)
			}
			v.Done = &connectors.DoneView{Step: v.Total, Title: "Connected", Body: connectors.Git(gv)}
		default:
			v.Done = &connectors.DoneView{Step: v.Total, Title: "Connected"}
			if n := len(k.Steps); n > 0 {
				v.Done.Title = k.Steps[n-1].Title
			}
		}
		return respond.HTML(c, http.StatusOK, connectors.Setup(v))
	}
	errs := fields(err, vals)
	if len(errs) == 0 {
		msg, ok := render.Refusal(err)
		if !ok {
			return middleware.HTTPError(err)
		}
		errs["general"] = msg
	}
	v := p.view(c, k, alt, vals, errs)
	if form.Get("pick") != "" {
		p.pickView(c, &v)
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return respond.HTML(c, http.StatusUnprocessableEntity, connectors.Setup(v))
}

// limitsIn is the memory and CPU the Tailscale form's Details section
// posted; 0 is a blank box. A number that does not parse is a refusal.
func limitsIn(form url.Values) (mem int, cpu float64, err error) {
	if m := strings.TrimSpace(form.Get("memory")); m != "" {
		if mem, err = strconv.Atoi(m); err != nil {
			return 0, 0, errs.Invalidf("memory_mb", "Give the memory in MB, at least 16.")
		}
	}
	if x := strings.TrimSpace(form.Get("cpu")); x != "" {
		if cpu, err = strconv.ParseFloat(x, 64); err != nil {
			return 0, 0, errs.Invalidf("cpu", "Give the CPU in cores, at least 0.05.")
		}
	}
	return mem, cpu, nil
}

// POST <base>/new/<kind>/validate/<field> (the field's value): the blur
// check of one field of the add form, by the kind's own shape rules: the
// same ones the submit applies.
func (p Panel) validate(c *echo.Context) error {
	k, err := p.Orch.ConnectorKindFor(p.Org(c), c.Param("kind"))
	if err != nil {
		return middleware.HTTPError(err)
	}
	form, err := c.FormValues()
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "bad form")
	}
	name := c.Param("field")
	msg, ok := checkField(k, name, form)
	if !ok {
		return c.NoContent(http.StatusOK)
	}
	return comp.OOBValidator(c, name, msg)
}

// checkField is the refusal text for the posted value of the add form's
// field name; false when the form has no such field.
func checkField(k service.ConnectorKind, name string, form url.Values) (string, bool) {
	for _, s := range formSteps(k, false) {
		for _, f := range s.Fields {
			if f.Name == name && !f.EditOnly {
				return f.Check(formValue(form, f)), true
			}
		}
	}
	return "", false
}

// fields is every field error in err, which may join several; one on a
// field the form does not have is the general message.
func fields(err error, form map[string]string) map[string]string {
	out := map[string]string{}
	var walk func(error)
	walk = func(e error) {
		if j, ok := e.(interface{ Unwrap() []error }); ok {
			for _, x := range j.Unwrap() {
				walk(x)
			}
			return
		}
		if inv, ok := errs.IsInvalid(e); ok {
			if _, on := form[inv.Field]; on {
				out[inv.Field] = inv.Msg
			} else {
				out["general"] = inv.Msg
			}
		}
	}
	walk(err)
	return out
}

func (p Panel) label(k service.Connector) string {
	if kd, err := p.Orch.ConnectorKindOf(k.Kind); err == nil {
		return kd.Label
	}
	return k.Kind
}

// Rows is the level's connectors in the list, each summed up by its
// capabilities: a pending one waits, one whose last check failed says so.
func (p Panel) Rows(c *echo.Context) ([]connectors.Row, error) {
	ctx, org := c.Request().Context(), p.Org(c)
	cs, err := p.Orch.ConnectorRows(ctx, org)
	if err != nil {
		return nil, err
	}
	n, err := p.Orch.DNSManaged(ctx, org)
	if err != nil {
		return nil, err
	}
	shares, err := p.shares(c)
	if err != nil {
		return nil, err
	}
	// what the lists say about the installs here; a viewer who may not manage gets none
	var ins []service.ConnectorInstallView
	if got, err := p.Orch.ConnectorInstalls(ctx, middleware.Principal(c), org); err == nil {
		ins = got
	}
	installs := map[string]service.ConnectorInstallView{}
	for _, in := range ins {
		installs[service.ConnectorKindName(in.ID)] = in
	}
	var out []connectors.Row
	for _, k := range cs {
		if p.Only != "" && !slices.Contains(k.Capabilities, p.Only) {
			continue
		}
		r := connectors.Row{
			ID: k.ID, Kind: p.label(k), Pending: k.Pending, Status: k.CheckError,
		}
		// the kind is the title: its name does not say it again
		r.Name = strings.TrimPrefix(k.Name, r.Kind+" · ")
		if sub := p.Orch.TailscaleRowSub(ctx, k.ID); sub != "" {
			r.Name = sub
		}
		if org == nil && p.Orch.IsTailscaleConnection(ctx, k.ID) {
			// the title is the connection's own name, the kind a small label
			if k.Name != r.Kind {
				r.KindLabel = r.Kind
			}
			r.Kind = k.Name
			if p.Orch.TailscaleJoiningAgain(ctx, k.ID) {
				r.Name, r.Idle, r.Busy = "", "Joining again", "Joining again. This can take a minute."
			}
		}
		if slices.Contains(k.Capabilities, service.CapDNS) {
			r.Summary = managed(n[k.ID])
		}
		if slices.Contains(k.Capabilities, service.CapGit) {
			if err := p.gitRow(c, k, shares, &r); err != nil {
				return nil, err
			}
		}
		settings := p.Base(c) + "/" + k.ID + "/settings"
		switch {
		case r.Drawer != "":
			r.Actions = []connectors.Action{{Label: "Manage", URL: r.Drawer, Drawer: true, Push: r.Push}}
		case k.Pending:
			r.Actions = []connectors.Action{{Label: "Continue", URL: p.Base(c) + "/" + k.ID + "/resume"}}
		case slices.Contains(k.Capabilities, service.CapDNS):
			r.Actions = []connectors.Action{{Label: "Manage domains", URL: settings + "?tab=domains"}, {Label: "Settings", URL: settings + "?tab=connection"}}
		case slices.Contains(k.Capabilities, service.CapGit) && p.Org(c) == nil:
			r.Actions = []connectors.Action{{Label: "Sharing", URL: settings + "?tab=git"}, {Label: "Settings", URL: settings + "?tab=connection"}}
		default:
			r.Actions = []connectors.Action{{Label: "Settings", URL: settings}}
		}
		held := false
		if org == nil && p.Orch.TailscaleRowSub(ctx, k.ID) != "" {
			st, _ := p.Orch.TailscaleUpdateState(ctx)
			r.Updating, r.UpdateErr = st.Updating, st.Err
			held = st.Updating || st.Blocked
		}
		// the update is the review of the list's version, never a button that installs;
		// the setup lists have no install route, so they offer none
		if p.Only == "" {
			UpdateRow(&r, installs[k.Kind], p.Base(c), held)
		}
		if org == nil && r.Idle == "" {
			r.Idle = p.Orch.TailscaleBusyChip(ctx, k.ID)
		}
		if install := p.Orch.TailscaleConnectionInstallID(ctx, k.ID); org == nil && install != "" {
			r.Actions = append(r.Actions, connectors.Action{
				Label: "Installation", URL: "/-/xconnectors/" + install + "?tab=settings", Drawer: true,
				Push: "/?" + url.Values{"drawer": {"xinstall:" + install}, "tab": {"settings"}}.Encode(),
			})
		} else if k.Pending {
			r.Name, r.Summary = "", ""
			r.Remove = comp.ConfirmView{
				Button: "Remove", Title: "Remove this setup?", Warning: "stackr forgets it. Nothing at the provider changes.",
				Action: p.Base(c) + "/" + k.ID + "/cancel",
			}
		} else if p.Delete != nil {
			r.Remove = p.Delete(c, k)
		}
		out = append(out, r)
	}
	// the first-run setup lists are not shown these: a row there would mark the step done
	if p.Only == "" {
		out = append(out, p.unconnected(c, ins, cs)...)
	}
	return out, nil
}

// unconnected is a row for each installed connector in ins that no
// connection in cs uses yet, in ins' order: the row finishes its setup
// and carries its update.
func (p Panel) unconnected(c *echo.Context, ins []service.ConnectorInstallView, cs []service.Connector) []connectors.Row {
	ctx, org := c.Request().Context(), p.Org(c)
	used := map[string]bool{}
	for _, k := range cs {
		used[k.Kind] = true
	}
	var out []connectors.Row
	for _, in := range ins {
		kind := service.ConnectorKindName(in.ID)
		// the server's Tailscale row is the admin's own
		if used[kind] || org == nil && p.Orch.IsTailscaleInstall(ctx, in.ID) {
			continue
		}
		drawer, push := "/-/xconnectors/"+in.ID, "/?drawer=xinstall:"+in.ID
		if org != nil {
			drawer, push = "/"+middleware.ScopeOf(c).Org.Slug+drawer, "?drawer=xinstall:"+in.ID
		}
		r := connectors.Row{ID: in.ID, Kind: in.Label, Idle: "Setup not finished"}
		install := connectors.Action{Label: "Installation", URL: drawer, Drawer: true, Push: push}
		if in.Lifecycle != nil {
			r.Idle, r.UpdateErr = in.Lifecycle.StatusText, in.Lifecycle.Error
			r.Actions = []connectors.Action{install}
		} else {
			if in.ManifestOK {
				r.Actions = append(r.Actions, connectors.Action{Label: "Finish setup", URL: p.Base(c) + "/new/" + kind + "?modal=1"})
			}
			r.Actions = append(r.Actions, install)
		}
		UpdateRow(&r, in, p.Base(c), in.Lifecycle != nil)
		out = append(out, r)
	}
	return out
}

// Warning is what removing connection k does, by its capabilities.
func Warning(k service.Connector) string { return service.ConnectorWarning(k) }
