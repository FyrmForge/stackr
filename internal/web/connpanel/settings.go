package connpanel

import (
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/FyrmForge/hamr/pkg/respond"
	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/ui/connectors"
	dnsui "github.com/FyrmForge/stackr/internal/ui/dns"
	"github.com/FyrmForge/stackr/internal/web/render"
)

// The settings dialog: the core's Connection and Used by tabs around each
// capability's own (DNS: Domains, Records; Git: Repos).

// tabs is connection k's tabs, in order: key and label.
func tabs(k service.Connector) [][2]string {
	out := [][2]string{{"connection", "Connection"}}
	if k.Pending {
		return out
	}
	if slices.Contains(k.Capabilities, service.CapDNS) {
		out = append(out, [2]string{"domains", "Domains"}, [2]string{"records", "Records"})
	}
	if k.RemovalState == "" && slices.Contains(k.Capabilities, service.CapGit) {
		out = append(out, [2]string{"git", "Repos"})
	}
	return append(out, [2]string{"used", "Used by"})
}

// Settings (GET <base>/:connector/settings?tab=): the settings dialog on
// a tab; asked from inside it (a tab), only its body.
func (p Panel) Settings(c *echo.Context) error {
	ctx := c.Request().Context()
	k, err := p.Orch.ConnectorStatus(ctx, p.Org(c), c.Param("connector"))
	if err != nil {
		return middleware.HTTPError(err)
	}
	ts := tabs(k)
	tab := c.QueryParam("tab")
	if !slices.ContainsFunc(ts, func(t [2]string) bool { return t[0] == tab }) {
		// opens on what the connection is for, its first capability's
		// tab; Connection when it has none
		tab = ts[0][0]
		if len(ts) > 2 {
			tab = ts[1][0]
		}
	}
	body, err := p.tab(c, k, tab)
	if err != nil {
		return middleware.HTTPError(err)
	}
	v := p.settingsView(c, k, tab, body)
	if c.QueryParam("tab") != "" && c.Request().Header.Get("HX-Target") == connectors.BodyID {
		return respond.HTML(c, http.StatusOK, connectors.Settings(v))
	}
	return respond.HTML(c, http.StatusOK, connectors.Modal(k.Name, p.Refresh(c), connectors.Settings(v)))
}

// settingsView is k's settings dialog on tab, body its content.
func (p Panel) settingsView(c *echo.Context, k service.Connector, tab string, body templ.Component) connectors.SettingsView {
	url := p.Base(c) + "/" + k.ID + "/settings?tab="
	v := connectors.SettingsView{Body: body}
	for _, t := range tabs(k) {
		v.Tabs = append(v.Tabs, connectors.TabLink{Label: t[1], URL: url + t[0], On: t[0] == tab})
	}
	if p.Delete != nil && service.ConnectorCanForget(k) {
		v.Delete = p.Delete(c, k)
	}
	return v
}

// OpenSettings is ?settings=<connection> on a connectors list: that
// connection's settings dialog, open on arrival (a problem's link to the
// Tailscale connection). nil without it or for a connection that is gone.
func (p Panel) OpenSettings(c *echo.Context) (templ.Component, error) {
	id := c.QueryParam("settings")
	if id == "" {
		return nil, nil
	}
	k, err := p.Orch.ConnectorStatus(c.Request().Context(), p.Org(c), id)
	if errors.Is(err, errs.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	body, err := p.tab(c, k, "connection")
	if err != nil {
		return nil, err
	}
	return connectors.Modal(k.Name, p.Refresh(c), connectors.Settings(p.settingsView(c, k, "connection", body))), nil
}

// OpenDomain is ?conn=&domain=&act=&under= on a connectors list, as the
// Domains page links it: connector conn's settings dialog on its Domains
// tab with Change scope on the domain's scope (act=rescope, under its
// name below the domain, "" all of it) or its records (act=records) open.
// nil without conn.
func (p Panel) OpenDomain(c *echo.Context) (templ.Component, error) {
	id, domain := c.QueryParam("conn"), c.QueryParam("domain")
	if id == "" {
		return nil, nil
	}
	k, err := p.Orch.ConnectorStatus(c.Request().Context(), p.Org(c), id)
	if errors.Is(err, errs.ErrNotFound) {
		return nil, nil // a stale link opens the list alone
	}
	if err != nil {
		return nil, err
	}
	base := p.DNSBase(c) + "/" + k.ID
	url, vals := base+"/records", map[string]string{"domain": domain}
	if c.QueryParam("act") == "rescope" {
		url, vals = base+"/rescope-preview", map[string]string{"domain": domain, "part": "all"}
		if u := c.QueryParam("under"); u != "" {
			vals["part"], vals["under"] = "under", u
		}
	}
	body := dnsui.LoadWith(k.ID, url, vals, p.label(k))
	return connectors.Modal(k.Name, p.Refresh(c), connectors.Settings(p.settingsView(c, k, "domains", body))), nil
}

func (p Panel) tab(c *echo.Context, k service.Connector, tab string) (templ.Component, error) {
	switch tab {
	case "domains":
		return dnsui.Load(k.ID, p.DNSBase(c)+"/"+k.ID+"/domains", p.label(k)), nil
	case "records":
		return p.records(c, k)
	case "git":
		v, err := p.gitView(c, k)
		return connectors.Git(v), err
	case "used":
		us, err := p.Orch.ConnectorUsages(c.Request().Context(), p.Org(c), k.ID)
		return connectors.Used(Usages(us)), err
	}
	if p.Org(c) == nil && p.Orch.IsTailscaleConnection(c.Request().Context(), k.ID) {
		p.Orch.TailscaleSeen(c.Request().Context(), k.ID) // opening it is the look the last "Saved." was for
	}
	v, err := p.connection(c, k, nil)
	return connectors.Connection(v), err
}

// connection is the Connection tab of k; vals, set, refill the credentials
// form after a refusal (never a secret).
func (p Panel) connection(c *echo.Context, k service.Connector, vals map[string]string) (connectors.ConnectionView, error) {
	base := p.Base(c) + "/" + k.ID
	v := connectors.ConnectionView{ID: k.ID, Name: k.Name, Kind: p.label(k), Rename: base + "/rename"}
	if k.RemovalState != "" {
		v.Rename, v.Status, v.Tone = "", k.CheckError, "warn"
		return v, nil
	}
	if k.Pending {
		v.Pending = "Not finished at " + v.Kind + " yet. It goes away after an hour."
		v.Rename = ""
		return v, nil
	}
	v.Check = base + "/check"
	if p.Org(c) == nil && p.Orch.IsTailscaleConnection(c.Request().Context(), k.ID) {
		ts, err := p.tsView(c.Request().Context(), c, k.ID, "")
		if err != nil {
			return v, err
		}
		v.TS = &ts
	}
	chip := ""
	if v.TS != nil && p.Org(c) == nil {
		chip = p.Orch.TailscaleBusyChip(c.Request().Context(), k.ID)
	}
	v.Status, v.Tone = statusChip(k, chip)
	if slices.Contains(k.Capabilities, service.CapSendMail) {
		v.TestMail, v.TestTo = base+"/test-mail", middleware.Principal(c).User.Email
		if to := c.FormValue("to"); to != "" {
			v.TestTo, v.TestOpen = to, true
		}
	}
	ctx := c.Request().Context()
	fs, cur, err := p.Orch.ConnectorCredentials(ctx, p.Org(c), k.ID)
	if err != nil {
		return v, err
	}
	if v.TestMail != "" {
		st, err := p.Orch.MailState(ctx)
		if err != nil {
			return v, err
		}
		v.AccountMail = "Off"
		if st.On {
			v.AccountMail = "On"
		}
	}
	if len(fs) > 0 {
		if vals == nil {
			vals = cur
		}
		v.Update = base + "/credentials"
		v.Fields = p.fieldsOf(c, fs, vals, nil, "")
	}
	return v, nil
}

// statusChip is the check's line and tone; a Tailscale connection's busy chip
// (joining, updating, not answering) goes before it, so the chip is not green
// while the device is not up.
func statusChip(k service.Connector, busy string) (string, string) {
	switch {
	case busy != "":
		return busy, "warn"
	case k.CheckedAt == nil:
		return "Not checked yet", ""
	case k.CheckError != "":
		return k.CheckError, "danger"
	}
	return "Working, checked " + ago(*k.CheckedAt), "success"
}

// ago words how long ago t was.
func ago(t time.Time) string {
	d := time.Since(t).Round(time.Minute)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		if m := int(d.Minutes()); m == 1 {
			return "1 min ago"
		} else {
			return itoa(m) + " min ago"
		}
	case d < 48*time.Hour:
		return itoa(int(d.Hours())) + " h ago"
	}
	return t.Local().Format("02-01 15:04")
}

func itoa(n int) string {
	if n < 10 {
		return string(rune('0' + n))
	}
	return itoa(n/10) + string(rune('0'+n%10))
}

// answerConn is the Connection tab again, an action's note or refusal on
// top; a provider's refusal is its text, not an error page.
func (p Panel) answerConn(c *echo.Context, k service.Connector, note string, actErr error, vals map[string]string) error {
	if k.ID == "" {
		var err error
		if k, err = p.Orch.ConnectorStatus(c.Request().Context(), p.Org(c), c.Param("connector")); err != nil {
			return middleware.HTTPError(err)
		}
	}
	v, err := p.connection(c, k, vals)
	if err != nil {
		return middleware.HTTPError(err)
	}
	v.CredsOpen, _ = c.Get(credsOpenKey).(bool)
	v.RenameAnswer, _ = c.Get(renameKey).(bool)
	status := http.StatusOK
	if actErr != nil {
		msg, ok := render.Refusal(actErr)
		if !ok {
			return middleware.HTTPError(actErr)
		}
		v.Error, status = msg, http.StatusUnprocessableEntity
		// the form here has no place under its fields: say each reason on top
		if fe := render.FieldErrs(actErr); len(fe) > 0 {
			names := slices.Sorted(maps.Keys(fe))
			parts := make([]string, 0, len(names))
			for _, n := range names {
				parts = append(parts, fe[n])
			}
			v.Error = strings.Join(parts, " ")
		}
	} else {
		v.Note = note
	}
	// the dialog's title follows a rename or a new account name
	return respond.HTML(c, status, templ.Join(connectors.Connection(v), connectors.ModalTitle(v.Name)))
}

// POST <base>/:connector/check: Check now.
func (p Panel) check(c *echo.Context) error {
	k, err := p.Orch.CheckConnector(c.Request().Context(), p.Org(c), c.Param("connector"))
	if err != nil {
		return middleware.HTTPError(err)
	}
	return p.answerConn(c, k, "", nil, nil)
}

// POST <base>/:connector/test-mail (to): a test email through the mail
// connector, answered on the Connection tab.
func (p Panel) testMail(c *echo.Context) error {
	ctx := c.Request().Context()
	err := p.Orch.SendTestMail(ctx, p.Org(c), c.Param("connector"), c.FormValue("to"))
	if errors.Is(err, errs.ErrNotFound) {
		return middleware.HTTPError(err)
	}
	return p.answerConn(c, service.Connector{}, "Test email sent.", err, nil)
}

// POST <base>/:connector/rename (name).
func (p Panel) rename(c *echo.Context) error {
	c.Set(renameKey, true) // its answer sits in the Rename form, by the field
	_, err := p.Orch.RenameConnectorAt(c.Request().Context(), p.Org(c), c.Param("connector"), c.FormValue("name"))
	return p.answerConn(c, service.Connector{}, "Renamed.", err, nil)
}

// renameKey marks an answer to the Rename form: its note and error sit there.
const renameKey = "conn_rename"

// credsOpenKey marks an answer to the credentials form: its section stays open.
const credsOpenKey = "conn_creds_open"

// retypeKey holds the secret fields the admin typed in a refused credentials
// form: they come back empty, with a hint to type them again.
const retypeKey = "conn_retype"

// POST <base>/:connector/credentials (the kind's fields): checked, then
// saved; a refusal keeps the old ones and refills the form but a secret.
func (p Panel) update(c *echo.Context) error {
	c.Set(credsOpenKey, true) // the form stays open after a save or a refusal
	// a join with new credentials outlives a reload or a closed dialog
	ctx, org, id := applyCtx(c), p.Org(c), c.Param("connector")
	fs, _, err := p.Orch.ConnectorCredentials(ctx, org, id)
	if err != nil {
		return middleware.HTTPError(err)
	}
	form, err := c.FormValues()
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "bad form")
	}
	vals := map[string]string{}
	for _, f := range fs {
		vals[f.Name] = formValue(form, f)
	}
	k, err := p.Orch.UpdateConnector(ctx, org, id, vals)
	if err != nil {
		retype := map[string]bool{}
		for _, f := range fs {
			if f.Secret {
				retype[f.Name] = vals[f.Name] != ""
				delete(vals, f.Name)
			}
		}
		c.Set(retypeKey, retype)
		return p.answerConn(c, service.Connector{}, "", err, vals)
	}
	note := "Saved and checked."
	if p.Org(c) == nil && p.Orch.TailscaleJoiningAgain(ctx, id) {
		note = "" // the new device is not up yet: the lines say joining again, and "Saved." comes with the device
	}
	return p.answerConn(c, k, note, nil, nil)
}

// Usages is us as rows, each path linked to its drawer.
func Usages(us []service.Usage) []connectors.UsageRow {
	out := make([]connectors.UsageRow, len(us))
	for i, u := range us {
		out[i] = connectors.UsageRow{Path: u.Path, What: u.What, Href: Href(u)}
	}
	return out
}

// Href is the drawer a usage opens: its level's page with the drawer. A
// usage that names no org (the "another org" row) opens nothing.
func Href(u service.Usage) string {
	if u.Org == "" {
		return ""
	}
	page := "/" + u.Org
	switch u.Level {
	case service.ScopeOrg:
		return page + "?drawer=org:" + u.ID
	case service.ScopeStack:
		return page + "/" + u.Stack + "?drawer=stack:" + u.ID
	case service.ScopeTile:
		return page + "/" + u.Stack + "/" + u.Env + "?drawer=tile:" + u.ID
	}
	return page
}

// InUse is err as a refusal listing where the thing is used, linked; nil
// when err is no InUse.
func InUse(err error) templ.Component {
	var in *service.InUse
	if !errors.As(err, &in) {
		return nil
	}
	return connectors.InUse(in.Msg, sentence(in.Tail), Usages(in.Usages))
}

// sentence is an InUse tail ("; unbind it first.") on its own line below
// the list: "Unbind it first."
func sentence(tail string) string {
	t := strings.TrimLeft(tail, "; .")
	if t == "" {
		return ""
	}
	return strings.ToUpper(t[:1]) + strings.TrimSuffix(t[1:], ".") + "."
}

// RemoveRefused answers a Remove refused because the connection is used:
// the usages, linked, on top of the settings dialog it was asked from.
// false: err is no such refusal, the level answers it.
func RemoveRefused(c *echo.Context, err error) (bool, error) {
	in := InUse(err)
	if in == nil {
		return false, nil
	}
	c.Response().Header().Set("HX-Retarget", "#"+connectors.BodyID)
	c.Response().Header().Set("HX-Reswap", "afterbegin")
	return true, respond.HTML(c, http.StatusUnprocessableEntity, in)
}

// records is the Records tab: stackr's own records, by domain.
func (p Panel) records(c *echo.Context, k service.Connector) (templ.Component, error) {
	rs, err := p.Orch.ConnectorRecords(c.Request().Context(), p.Org(c), k.ID)
	if err != nil {
		return nil, err
	}
	var groups []connectors.RecordGroup
	for _, r := range rs {
		if len(groups) == 0 || groups[len(groups)-1].Domain != r.Domain {
			groups = append(groups, connectors.RecordGroup{Domain: r.Domain})
		}
		row := connectors.RecordRow{Name: r.Name, Type: r.Type, Value: r.Value, Host: r.Host, Node: r.Node}
		if r.Usage != nil {
			row.Usage = connectors.UsageRow{Path: r.Usage.Path, Href: Href(*r.Usage)}
		}
		g := &groups[len(groups)-1]
		g.Rows = append(g.Rows, row)
	}
	return connectors.Records(groups), nil
}
