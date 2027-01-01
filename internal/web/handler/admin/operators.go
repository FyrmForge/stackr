package admin

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/FyrmForge/hamr/pkg/htmx"
	hamrmw "github.com/FyrmForge/hamr/pkg/middleware"
	"github.com/FyrmForge/hamr/pkg/respond"
	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/api/stream/wire"
	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	comp "github.com/FyrmForge/stackr/internal/ui/components"
	ui "github.com/FyrmForge/stackr/internal/ui/drawer/admin"
	"github.com/FyrmForge/stackr/internal/web/render"
)

// opBase is where the Operators section's actions hang. Its live stream sits
// at opBase + "/-/live": no operator name can start with "-", so it never
// shadows an operator's page.
const opBase = ui.Base + "/operators"

// operatorsEvery is how often the section's stream re-reads the list.
var operatorsEvery = 2 * time.Second

// maxOperatorUpload is how much of an uploaded file is read. One byte past
// the largest file the service takes, so an overlong file is refused there.
const maxOperatorUpload = 1<<20 + 1

// fromTop swaps the page in and shows its top: the button pressed sits far
// down, and warnings, what changes and a refusal are first.
const fromTop = "outerHTML show:" + ui.Target + ":top"

// mountOperators is the Operators section's actions. Reading needs admin.read
// (the section and its live stream); every write needs serverdefaults.set.
func (h *handler) mountOperators(g *echo.Group, a *middleware.Access) {
	w := a.Require("serverdefaults.set")
	g.GET(opBase+"/:name", h.operatorPage, a.LoginFirst(), a.Require("admin.read"))
	stream.GET(g, opBase+"/-/live", wire.Flip, h.operatorsLive, a.Require("admin.read"))
	g.POST(opBase+"/review", h.reviewOperator, w)
	g.POST(opBase, h.importOperator, w)
	g.POST(opBase+"/:name/share", h.act("operators", h.shareOperator), w)
	g.POST(opBase+"/:name/delete", h.removeOperator, w)
}

// reviewOperator reads the pasted text, the upload or the link and shows what
// it does. Nothing is stored; the approve form posts back what was reviewed.
func (h *handler) reviewOperator(c *echo.Context) error {
	in := service.OperatorInput{YAML: c.FormValue("yaml"), Source: "paste", Link: strings.TrimSpace(c.FormValue("link"))}
	used := "yaml"
	if in.Link != "" {
		used = "link"
	}
	if fh, err := c.FormFile("file"); err == nil && fh.Filename != "" {
		text, rerr := readUpload(fh)
		if rerr != nil {
			return h.answer(c, "operators", "", extra{}, onField(rerr, "file"))
		}
		in.YAML, in.Source, used = text, "upload", "file"
	}
	rv, err := h.orch.ReviewOperator(c.Request().Context(), in)
	if err != nil {
		return h.answer(c, "operators", "", extra{}, onField(err, used))
	}
	c.Response().Header().Set("HX-Reswap", fromTop)
	return h.answer(c, "operators", "", extra{review: &rv}, nil)
}

// onField names the field a review error belongs under: the one the file came
// from, unless the error already names its own field.
func onField(err error, field string) error {
	bad, ok := errs.IsInvalid(err)
	if !ok || bad.Field != "" {
		return err
	}
	bad.Field = field
	return bad
}

// readUpload is the uploaded file's text, read up to maxOperatorUpload.
func readUpload(fh *multipart.FileHeader) (string, error) {
	f, err := fh.Open()
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxOperatorUpload))
	return string(b), err
}

// importOperator stores the reviewed file exactly as it was reviewed, then
// lands on the operator's page, where sharing is.
func (h *handler) importOperator(c *echo.Context) error {
	update := c.FormValue("update") == "1"
	// a missing or bad number reads as 0, which an update refuses
	current, _ := strconv.Atoi(c.FormValue("current"))
	op, err := h.orch.ImportOperator(c.Request().Context(), middleware.Principal(c), service.OperatorImport{
		YAML:    c.FormValue("yaml"),
		Hash:    c.FormValue("hash"),
		Digest:  c.FormValue("digest"),
		Source:  c.FormValue("source"),
		Update:  update,
		Current: current,
	})
	if err != nil {
		c.Response().Header().Set("HX-Reswap", fromTop)
		return h.answer(c, "operators", "", extra{}, err)
	}
	label := cmp.Or(op.Label, op.Name)
	msg := label + " imported. Share it so orgs can use it."
	if update {
		msg = label + " updated."
	}
	hamrmw.SetFlash(c, msg, hamrmw.FlashSuccess)
	return respond.Redirect(c, opBase+"/"+op.Name)
}

// shareOperator sets who may use the operator: every org, the orgs ticked, or
// none (server admins only).
func (h *handler) shareOperator(c *echo.Context) (string, *service.Job, error) {
	f, err := c.FormValues()
	if err != nil {
		return "", nil, err
	}
	mode := f.Get("share")
	var orgs []string
	if mode == comp.ShareOnly {
		orgs = f["org"] // the ticked orgs count only in that mode
	}
	_, err = h.orch.ShareOperator(c.Request().Context(), middleware.Principal(c), c.Param("name"), mode == comp.ShareAll, orgs)
	return "Saved.", nil, err
}

// removeOperator deletes the operator. A refusal stays on its page and lists
// the instances that run it; a removal goes back to the list.
func (h *handler) removeOperator(c *echo.Context) error {
	if err := h.orch.RemoveOperator(c.Request().Context(), middleware.Principal(c), c.Param("name")); err != nil {
		return h.answer(c, "operators", "", extra{}, err)
	}
	hamrmw.SetFlash(c, "Operator removed.", hamrmw.FlashSuccess)
	return respond.Redirect(c, ui.Href("operators"))
}

// operatorPage is one operator's page: the page, or for an htmx request aimed
// anywhere but #main the view alone.
func (h *handler) operatorPage(c *echo.Context) error {
	r := c.Request()
	if htmx.IsHTMX(r) && r.Header.Get(htmx.HeaderTarget) != "main" && r.Header.Get(htmx.HeaderHistoryRestore) != "true" {
		return h.answer(c, "operators", "", extra{}, nil)
	}
	f, body, err := h.view(c, "operators", extra{})
	if err != nil {
		return middleware.HTTPError(err)
	}
	return render.Page(c, http.StatusOK, "Server settings", ui.Page(f, body))
}

// operatorsTab is the list, or one operator's page when the path names it.
func (h *handler) operatorsTab(c *echo.Context, x extra) (templ.Component, error) {
	ctx := c.Request().Context()
	v := ui.OperatorsView{Write: h.canWrite(c), Home: opBase, Live: opBase, Stream: h.operatorsStream(c, "")}
	if name := c.Param("name"); name != "" {
		d, err := h.operatorDetail(c, name)
		if err != nil {
			return nil, err
		}
		v.Detail, v.Live, v.Stream = &d, opBase+"/"+name, h.operatorsStream(c, name)
		return ui.Operators(v), nil
	}
	ops, err := h.orch.Operators(ctx)
	if err != nil {
		return nil, err
	}
	for _, op := range ops {
		v.Rows = append(v.Rows, ui.OperatorRow{
			Name: op.Name, Label: cmp.Or(op.Label, op.Name), Version: op.Version,
			Revision: strconv.Itoa(op.Revision), Shared: sharedText(op), Href: opBase + "/" + op.Name,
		})
	}
	v.Import = ui.ImportForm{Action: opBase + "/review"}
	if f := refill(c, opBase+"/review"); f != nil {
		v.Import.Yaml, v.Import.Link, v.Import.Refused = f.Get("yaml"), f.Get("link"), true
	}
	if x.review != nil {
		r := reviewView(*x.review)
		v.Review = &r
	}
	return ui.Operators(v), nil
}

// operatorDetail is one operator: its current file or the older revision asked
// for, its revisions, the instances that run them, and its sharing.
func (h *handler) operatorDetail(c *echo.Context, name string) (ui.OperatorDetail, error) {
	ctx := c.Request().Context()
	rev, _ := strconv.Atoi(c.QueryParam("revision"))
	d, err := h.orch.Operator(ctx, name, rev)
	if err != nil {
		return ui.OperatorDetail{}, err
	}
	orgs, err := h.orch.AllOrgs(ctx)
	if err != nil {
		return ui.OperatorDetail{}, err
	}
	out := ui.OperatorDetail{
		Name: d.Name, Label: cmp.Or(d.Label, d.Name), Version: d.Version, Shared: sharedText(d.OperatorView),
		ShareAction: opBase + "/" + name + "/share", CurrentHref: opBase + "/" + name,
		Remove: comp.ConfirmView{
			Button:  "Remove",
			Title:   "Remove " + name + "?",
			Warning: "Its revisions go with it. Refused while an instance runs one.",
			Action:  opBase + "/" + name + "/delete",
			Target:  ui.Target,
			Quiet:   true,
		},
	}
	if d.Current != nil {
		f := fileView(*d.Current)
		out.Current = &f
	}
	if d.Shown != nil {
		f := fileView(*d.Shown)
		out.Shown, out.ShownNumber = &f, strconv.Itoa(rev)
	}
	for _, r := range slices.Backward(d.Revisions) { // newest first
		row := ui.OperatorRevision{
			Number: strconv.Itoa(r.Number), Version: r.Version, Current: r.Current,
			Approver: cmp.Or(r.ApprovedByName, "unknown"), Date: r.CreatedAt.Format("02-01"),
			Uses: strconv.Itoa(r.Uses),
		}
		if !r.Current {
			row.Href = opBase + "/" + name + "?revision=" + strconv.Itoa(r.Number) + "#operators-file"
		}
		out.Versions = append(out.Versions, row)
	}
	for _, u := range d.Users {
		out.Users = append(out.Users, ui.OperatorUser{Path: u.Path, Revision: strconv.Itoa(u.Revision)})
	}
	// the form as it stands: what was typed when a share was refused, else what is stored
	mode, picked := comp.ShareServer, d.OrgIDs
	switch {
	case d.AllOrgs:
		mode = comp.ShareAll
	case len(d.OrgIDs) > 0:
		mode = comp.ShareOnly
	}
	if f := refill(c, out.ShareAction); f != nil {
		out.ShareOpen, mode, picked = true, f.Get("share"), f["org"]
	}
	out.Share = comp.ShareView{ModeName: "share", OrgName: "org", Mode: mode}
	for _, o := range orgs {
		out.Share.Orgs = append(out.Share.Orgs, comp.ShareOrg{ID: o.ID, Name: o.Name, On: slices.Contains(picked, o.ID)})
	}
	return out, nil
}

// operatorsLive sends "operators" when the list, or the named operator, moves
// from the mark the page drew. When the named operator is gone the stream ends
// and the page reloads once.
func (h *handler) operatorsLive(c *echo.Context) error {
	name := c.QueryParam("name")
	flips := stream.Flips("operators", operatorsEvery, c.QueryParam("was"), func(ctx context.Context) (string, error) {
		return h.operatorsState(ctx, name)
	})
	return stream.Watch(c, func(ctx context.Context) ([]stream.Msg, error) {
		if name != "" {
			if _, err := h.orch.Operator(ctx, name, 0); errors.Is(err, errs.ErrNotFound) {
				return nil, stream.ErrEnd
			}
		}
		return flips(ctx)
	})
}

// operatorsState is what the section shows, as text: the list, and the named
// operator's revisions and instances.
func (h *handler) operatorsState(ctx context.Context, name string) (string, error) {
	ops, err := h.orch.Operators(ctx)
	if err != nil {
		return "", err
	}
	s := fmt.Sprintf("%+v", ops)
	if name != "" {
		d, err := h.orch.Operator(ctx, name, 0)
		if err != nil {
			return "", err
		}
		s += fmt.Sprintf("|%+v|%+v", d.Revisions, d.Users)
	}
	return s, nil
}

// operatorsStream is the live URL with the mark of the state the page is
// about to draw.
func (h *handler) operatorsStream(c *echo.Context, name string) string {
	q := url.Values{"name": {name}}
	if s, err := h.operatorsState(c.Request().Context(), name); err == nil {
		q.Set("was", stream.Mark(s))
	}
	return opBase + "/-/live?" + q.Encode()
}

// canWrite is whether the account may import, share and remove; a reader sees
// the section without those controls.
func (h *handler) canWrite(c *echo.Context) bool {
	p := middleware.Principal(c)
	return p != nil && authz.Can(p.Access, "serverdefaults.set", authz.Resource{}) == nil
}

// reviewView is a checked file as the review shows it, with the approve form's
// values and, for an update, what changes from the revision that runs now.
func reviewView(rv service.OperatorReview) ui.OperatorReview {
	return ui.OperatorReview{
		File:    fileView(rv),
		Action:  opBase,
		Update:  rv.CurrentRevision > 0,
		Current: strconv.Itoa(rv.CurrentRevision),
		Changes: rv.Changes,
		YAML:    rv.YAML, Hash: rv.Hash, Digest: rv.Digest, Source: rv.Source,
	}
}

// fileView is an operator file as text, the same for a review and a revision.
func fileView(r service.OperatorReview) ui.OperatorFile {
	f := ui.OperatorFile{
		Name: r.Name, Label: r.Label, Description: r.Description, Version: r.Version,
		Image: r.Image, Pinned: r.Pinned, Restart: r.Restart,
		Slices: slicesText(r.Slices), Note: r.Slices.Note, Source: sourceWords(r.Source), Warnings: r.Warnings,
	}
	if r.Port != 0 {
		f.Port = strconv.Itoa(r.Port)
	}
	f.Volumes = r.Volumes
	for _, e := range r.Env {
		f.Env = append(f.Env, ui.OperatorKV{Name: e.Name, Value: e.Value})
	}
	if r.Start != nil {
		// the start has neither a name nor a time limit: the heading says it
		s := runView(*r.Start)
		s.Name, s.Timeout = "", ""
		f.Start = &s
	}
	for _, a := range r.Actions {
		f.Actions = append(f.Actions, runView(a))
	}
	for _, o := range r.Outputs {
		f.Outputs = append(f.Outputs, ui.OperatorOutput{Name: o.Name, Template: o.Template, Secret: o.Secret})
	}
	return f
}

// sourceWords says where a file came from: a link is shown as it was given.
func sourceWords(s string) string {
	switch s {
	case "paste":
		return "Pasted"
	case "upload":
		return "Uploaded"
	case "cli":
		return "From the CLI"
	}
	return s
}

// runView is a start script or an action as text.
func runView(r service.OperatorRun) ui.OperatorRun {
	return ui.OperatorRun{
		Name: r.Name, Script: r.Script, Command: quoteArgs(r.Command),
		Timeout: strconv.Itoa(r.TimeoutSeconds), Password: passwordWords(r.Password),
	}
}

// quoteArgs is a command's argv as one line. An argument with a space, or an
// empty one, is shown in double quotes so the line says where it ends.
func quoteArgs(argv []string) string {
	out := make([]string, 0, len(argv))
	for _, a := range argv {
		if a == "" || strings.ContainsAny(a, " \t") {
			a = `"` + strings.ReplaceAll(a, `"`, `\"`) + `"`
		}
		out = append(out, a)
	}
	return strings.Join(out, " ")
}

// passwordWords says how the password reaches a script; "" when it gets none.
func passwordWords(how string) string {
	switch how {
	case "env":
		return "Password as env."
	case "stdin":
		return "Password on stdin."
	}
	return ""
}

// slicesText is the slice word and its slot range.
func slicesText(s service.OperatorSlices) string {
	if !s.Numbered {
		return s.Noun + ", no slot numbers"
	}
	return fmt.Sprintf("%s, slots %d to %d", s.Noun, s.First, s.Last)
}

// sharedText is an operator's sharing: the orgs by slug, or who sees it when
// no org does.
func sharedText(v service.OperatorView) string {
	switch {
	case v.AllOrgs:
		return "Every org"
	case len(v.OrgSlugs) == 0:
		return "No org yet, only admins see it"
	}
	return strings.Join(v.OrgSlugs, ", ")
}
