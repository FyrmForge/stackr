package connpanel

import (
	"cmp"
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/FyrmForge/hamr/pkg/respond"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/ui/connectors"
	"github.com/FyrmForge/stackr/internal/web/render"
)

// Installing an outside connector and updating one: the image, the review,
// the run. The registry login is asked at step 1 and again at the review
// (it is not kept anywhere in between), and goes to the service for that
// one call.

const installSteps = 3

// InstallKind is the picker's last row, for a level whose viewer may
// install.
func (p Panel) InstallKind(c *echo.Context) connectors.Kind {
	return connectors.Kind{Name: "Install a connector", Hint: "Run one somebody else wrote.", URL: p.Base(c) + "/install"}
}

// MountInstall adds the install and update screens under prefix behind
// gate. The state changing ones are POSTs, behind the panel's cross site
// guard like their neighbours.
func (p Panel) MountInstall(g *echo.Group, prefix string, gate echo.MiddlewareFunc) {
	g.GET(prefix+"/install", p.installForm, gate)
	g.POST(prefix+"/install", p.installPlan, gate)
	g.POST(prefix+"/install/apply", p.installApply, gate)
	g.GET(prefix+"/installs/:install/update", p.updateForm, gate)
	g.POST(prefix+"/installs/:install/update", p.updatePlan, gate)
	g.POST(prefix+"/installs/:install/update/apply", p.updateApply, gate)
}

func (p Panel) installURL(c *echo.Context) string { return p.Base(c) + "/install" }

func (p Panel) updateURL(c *echo.Context) string {
	return p.Base(c) + "/installs/" + c.Param("install") + "/update"
}

// login is the registry login of a form: both fields trimmed of nothing but
// the user's edges, the password as typed.
func login(c *echo.Context) (user, pass string) {
	return strings.TrimSpace(c.FormValue("reg_user")), c.FormValue("reg_pass")
}

// refusal is the words of an error the person can act on; ok false = a
// real failure (or not found), for the error page.
func refusal(err error) (string, bool) {
	if msg, ok := render.Refusal(err); ok {
		return msg, true
	}
	return "", false
}

func (p Panel) imageView(c *echo.Context, update bool, image, user, msg string) connectors.ImageView {
	v := connectors.ImageView{
		Post: p.installURL(c), Image: image, User: user, Error: msg, Login: user != "",
		Total: installSteps, Title: "Image", Button: "Read it",
	}
	if update {
		v.Post = p.updateURL(c)
		return v
	}
	if p.Back != nil {
		v.Back = p.Back(c)
	}
	return v
}

// posted is the review's own fields as they came back, kept when a refusal
// shows the review again.
type posted struct{ node, memory, cpu string }

// reviewView is the review of plan pl. typed is the reference a Back to step
// 1 shows again; cur is the install an update changes (nil = an install).
func (p Panel) reviewView(c *echo.Context, pl service.ConnectorPlan, typed, user string, needLogin bool, cur *service.ConnectorInstallView, got posted, msg string) connectors.ReviewView {
	v := connectors.ReviewView{
		Post: p.installURL(c) + "/apply", Total: installSteps, Error: msg,
		Label: pl.Label, Hint: pl.Hint, Version: pl.Version, SeesLogins: pl.SeesProviderLogins,
		Image: pl.Image, Source: typed, Digest: pl.Digest, LimitsNote: pl.LimitsNote,
		SettingsRevision: pl.SettingsRevision, Lifecycle: lifecycleStages(pl.Lifecycle),
		Memory: strconv.Itoa(pl.MemoryMB), CPU: strconv.FormatFloat(pl.CPU, 'f', -1, 64),
		Editable: cur == nil, NeedLogin: needLogin, LoginUser: user,
		Button: "Install", Busy: "Installing. This can take a minute.", BusyButton: "Installing",
	}
	for _, j := range pl.Jobs {
		v.Jobs = append(v.Jobs, j.Words)
	}
	for _, x := range pl.Permissions {
		v.Perms = append(v.Perms, permOf(x))
	}
	for _, h := range pl.Hosts {
		v.Hosts = append(v.Hosts, connectors.Host{Host: h.Host, Reason: h.Reason})
	}
	if cur != nil {
		v.Post = p.updateURL(c) + "/apply"
		v.NodeName, v.Memory, v.CPU = cur.NodeName, strconv.Itoa(cur.MemoryMB), strconv.FormatFloat(cur.CPU, 'f', -1, 64)
		v.Button, v.Busy, v.BusyButton = "Update", "Updating. This can take a minute.", "Updating"
		if ch := pl.Change; ch != nil {
			v.Change = changeView(*ch)
			if len(ch.PermissionsAdded) > 0 {
				v.Button = "Approve and update"
			}
		}
		if len(v.Lifecycle) > 0 {
			v.Button, v.Busy, v.BusyButton = "Approve and start upgrade", "Submitting the reviewed upgrade.", "Starting upgrade"
		}
		return v
	}
	if len(v.Lifecycle) > 0 {
		v.Button, v.Busy, v.BusyButton = "Approve and start install", "Submitting the reviewed installation.", "Starting install"
	}
	if p.Back != nil {
		q := url.Values{"image": {typed}}
		if user != "" {
			q.Set("reg_user", user)
		}
		v.Back = p.installURL(c) + "?" + q.Encode()
	}
	pick := got.node
	if got.memory != "" {
		v.Memory = got.memory
	}
	if got.cpu != "" {
		v.CPU = got.cpu
	}
	if pick == "" {
		for _, n := range pl.Nodes {
			if n.Default {
				pick = n.ID
			}
		}
	}
	for _, n := range pl.Nodes {
		on := n.ID == pick && n.Why == ""
		v.Nodes = append(v.Nodes, connectors.NodeChoice{ID: n.ID, Name: n.Name, Why: n.Why, Picked: on})
		if on {
			v.NodeName = n.Name
		}
	}
	return v
}

func permOf(x service.ConnectorPermission) connectors.Perm {
	return connectors.Perm{Name: x.Name, Words: x.Words, Reason: x.Reason, Dangerous: x.Dangerous}
}

func lifecycleStages(stages []service.ConnectorLifecycleStageView) []connectors.LifecycleStage {
	var out []connectors.LifecycleStage
	for _, stage := range stages {
		if stage.Declared {
			out = append(out, connectors.LifecycleStage{
				Name: stage.Stage, Warnings: stage.Warnings, Steps: LifecycleSteps(stage.Steps),
			})
		}
	}
	return out
}

func LifecycleSteps(steps []service.ConnectorLifecycleStepView) []connectors.LifecycleStep {
	out := make([]connectors.LifecycleStep, 0, len(steps))
	for _, step := range steps {
		out = append(out, connectors.LifecycleStep{Name: step.Name, Description: step.Description, Warnings: step.Warnings, RetrySafe: step.RetrySafe})
	}
	return out
}

func lifecycleDrawer(c *echo.Context, id string) error {
	page := "/"
	if org := middleware.ScopeOf(c).Org; org != nil {
		page += org.Slug
	}
	return respond.Redirect(c, page+"?"+url.Values{"drawer": {"xinstall:" + id}}.Encode())
}

func changeView(ch service.ConnectorChange) *connectors.ChangeView {
	v := &connectors.ChangeView{From: ch.VersionFrom, To: ch.VersionTo}
	for _, x := range ch.PermissionsAdded {
		v.Added = append(v.Added, permOf(x))
	}
	for _, x := range ch.PermissionsRemoved {
		v.Removed = append(v.Removed, permOf(x))
	}
	for _, h := range ch.HostsAdded {
		v.HostsAdded = append(v.HostsAdded, connectors.Host{Host: h.Host, Reason: h.Reason})
	}
	for _, h := range ch.HostsRemoved {
		v.HostsRemoved = append(v.HostsRemoved, connectors.Host{Host: h.Host, Reason: h.Reason})
	}
	if ch.LimitsChanged {
		v.Limits = "It suggests " + strconv.Itoa(ch.MemoryTo) + " MB and " + strconv.FormatFloat(ch.CPUTo, 'f', -1, 64) + " CPU. Your limits stay as they are."
	}
	return v
}

// GET <base>/install (?image=, ?reg_user= kept from a step back): step 1,
// into the open dialog.
func (p Panel) installForm(c *echo.Context) error {
	v := p.imageView(c, false, c.QueryParam("image"), c.QueryParam("reg_user"), "")
	return respond.HTML(c, http.StatusOK, connectors.InstallImage(v))
}

// POST <base>/install (image, reg_user, reg_pass): read the image. The
// review, or step 1 again with the refusal under the image field.
func (p Panel) installPlan(c *echo.Context) error {
	image := strings.TrimSpace(c.FormValue("image"))
	user, pass := login(c)
	pl, err := p.Orch.PlanConnectorInstall(c.Request().Context(), middleware.Principal(c), service.ConnectorPlanIn{
		OrgID: p.Org(c), Image: image, User: user, Password: pass, SupportsLifecycle: true,
	})
	if err != nil {
		msg, ok := refusal(err)
		if !ok {
			return middleware.HTTPError(err)
		}
		return respond.HTML(c, http.StatusUnprocessableEntity, connectors.InstallImage(p.imageView(c, false, image, user, msg)))
	}
	v := p.reviewView(c, pl, image, user, user != "" || pass != "", nil, posted{}, "")
	return respond.HTML(c, http.StatusOK, connectors.InstallReview(v))
}

// installIn is the install the review posted. A number that does not parse
// is a refusal, not a silent default.
func installIn(c *echo.Context, org *string) (service.ConnectorInstallIn, posted, error) {
	form, err := c.FormValues()
	if err != nil {
		return service.ConnectorInstallIn{}, posted{}, echo.NewHTTPError(http.StatusBadRequest, "bad form")
	}
	user, pass := login(c)
	got := posted{node: form.Get("node"), memory: strings.TrimSpace(form.Get("memory")), cpu: strings.TrimSpace(form.Get("cpu"))}
	in := service.ConnectorInstallIn{
		SupportsLifecycle: true,
		OrgID:             org, Image: strings.TrimSpace(form.Get("image")), Digest: strings.TrimSpace(form.Get("digest")),
		Source: strings.TrimSpace(form.Get("source")), NodeID: got.node, Approved: form["approved"], User: user, Password: pass,
	}
	if got.memory != "" {
		if in.MemoryMB, err = strconv.Atoi(got.memory); err != nil {
			return in, got, errs.Invalidf("memory_mb", "Give the memory in MB, at least 16.")
		}
	}
	if got.cpu != "" {
		if in.CPU, err = strconv.ParseFloat(got.cpu, 64); err != nil {
			return in, got, errs.Invalidf("cpu", "Give the CPU in cores, at least 0.05.")
		}
	}
	return in, got, nil
}

// applyCtx is the context of a request that applies an install or an update.
// The panel's request timeout (30 seconds) is shorter than the install's own
// wait for the health check: on the request's context the service's sentence
// would be ready, but rendering it fails with "context deadline exceeded" and
// the person sees "Request failed 503". The service bounds the work itself
// (installBudget) and closing the dialog must not stop it, so the request
// drops the timeout and the client's cancel, and renders on what is left.
// There is no cancel to defer: the error page of a failed request is
// rendered after the handler returns.
func applyCtx(c *echo.Context) context.Context {
	ctx := context.WithoutCancel(c.Request().Context())
	c.SetRequest(c.Request().WithContext(ctx))
	return ctx
}

// POST <base>/install/apply (image, digest, node, memory, cpu, approved,
// reg_user, reg_pass): install. It can take a minute or more; the install
// goes on if the person closes the dialog. A refusal shows the review again
// with the reason on top.
func (p Panel) installApply(c *echo.Context) error {
	ctx := applyCtx(c)
	in, got, err := installIn(c, p.Org(c))
	var view service.ConnectorInstallView
	if err == nil {
		view, err = p.Orch.InstallConnector(ctx, middleware.Principal(c), in)
	}
	if err != nil {
		return p.installRefused(ctx, c, in, got, err)
	}
	if view.Lifecycle != nil || view.LastLifecycle != nil {
		return lifecycleDrawer(c, view.ID)
	}
	done := connectors.InstalledView{Total: installSteps, Title: "Install", Message: "Installed. Add a connection to use it."}
	if p.Back != nil {
		done.Next = p.Back(c)
	}
	return respond.HTML(c, http.StatusOK, connectors.InstallDone(done))
}

// installRefused is the review again, read afresh, with the refusal on top;
// when the image cannot be read any more, step 1 holds the refusal.
func (p Panel) installRefused(ctx context.Context, c *echo.Context, in service.ConnectorInstallIn, got posted, err error) error {
	msg, ok := refusal(err)
	if !ok {
		return middleware.HTTPError(err)
	}
	pl, perr := p.Orch.PlanConnectorInstall(ctx, middleware.Principal(c), service.ConnectorPlanIn{
		OrgID: in.OrgID, Image: in.Image, User: in.User, Password: in.Password, SupportsLifecycle: true,
	})
	if perr != nil {
		return respond.HTML(c, http.StatusUnprocessableEntity, connectors.InstallImage(p.imageView(c, false, cmp.Or(in.Source, in.Image), in.User, msg)))
	}
	v := p.reviewView(c, pl, cmp.Or(in.Source, in.Image), in.User, in.User != "" || in.Password != "", nil, got, msg)
	return respond.HTML(c, http.StatusUnprocessableEntity, connectors.InstallReview(v))
}

// GET <base>/installs/:install/update (?image=, ?body=1 only the step): the
// update's step 1 in a dialog of its own, the new image asked for.
func (p Panel) updateForm(c *echo.Context) error {
	cur, err := p.Orch.ConnectorInstallOf(c.Request().Context(), middleware.Principal(c), p.Org(c), c.Param("install"))
	if err != nil {
		return middleware.HTTPError(err)
	}
	image := c.QueryParam("image")
	if image == "" {
		image = cur.Source
	}
	body := connectors.InstallImage(p.imageView(c, true, image, c.QueryParam("reg_user"), ""))
	if c.QueryParam("body") != "" {
		return respond.HTML(c, http.StatusOK, body)
	}
	return respond.HTML(c, http.StatusOK, connectors.Modal("Update "+cur.Label, "", body))
}

// POST <base>/installs/:install/update (image, reg_user, reg_pass): read the
// new version. The review with what changes on top, or step 1 with the
// refusal.
func (p Panel) updatePlan(c *echo.Context) error {
	ctx, by, org, id := c.Request().Context(), middleware.Principal(c), p.Org(c), c.Param("install")
	image := strings.TrimSpace(c.FormValue("image"))
	user, pass := login(c)
	cur, err := p.Orch.ConnectorInstallOf(ctx, by, org, id)
	if err != nil {
		return middleware.HTTPError(err)
	}
	pl, err := p.Orch.PlanConnectorUpdate(ctx, by, org, id, service.ConnectorPlanIn{OrgID: org, Image: image, User: user, Password: pass, SupportsLifecycle: true})
	if err != nil {
		msg, ok := refusal(err)
		if !ok {
			return middleware.HTTPError(err)
		}
		return respond.HTML(c, http.StatusUnprocessableEntity, connectors.InstallImage(p.imageView(c, true, image, user, msg)))
	}
	v := p.reviewView(c, pl, image, user, user != "" || pass != "", &cur, posted{}, "")
	return respond.HTML(c, http.StatusOK, connectors.InstallReview(v))
}

// POST <base>/installs/:install/update/apply (image, digest, approved,
// reg_user, reg_pass): update. The service says when it put the old version
// back; that sentence is shown on the review.
func (p Panel) updateApply(c *echo.Context) error {
	ctx := applyCtx(c)
	by, org, id := middleware.Principal(c), p.Org(c), c.Param("install")
	form, err := c.FormValues()
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "bad form")
	}
	user, pass := login(c)
	req := service.ConnectorUpdateIn{
		SupportsLifecycle: true, SettingsRevision: form.Get("settings_revision"),
		Image: strings.TrimSpace(form.Get("image")), Digest: strings.TrimSpace(form.Get("digest")),
		Source: strings.TrimSpace(form.Get("source")), Approved: form["approved"], User: user, Password: pass,
	}
	view, err := p.Orch.UpdateConnectorInstall(ctx, by, org, id, req)
	if err != nil {
		msg, ok := refusal(err)
		if !ok {
			return middleware.HTTPError(err)
		}
		cur, cerr := p.Orch.ConnectorInstallOf(ctx, by, org, id)
		if cerr != nil {
			return middleware.HTTPError(cerr)
		}
		pl, perr := p.Orch.PlanConnectorUpdate(ctx, by, org, id, service.ConnectorPlanIn{OrgID: org, Image: req.Image, User: user, Password: pass, SupportsLifecycle: true})
		if perr != nil {
			return respond.HTML(c, http.StatusUnprocessableEntity, connectors.InstallImage(p.imageView(c, true, cmp.Or(req.Source, req.Image), user, msg)))
		}
		v := p.reviewView(c, pl, cmp.Or(req.Source, req.Image), user, user != "" || pass != "", &cur, posted{}, msg)
		return respond.HTML(c, http.StatusUnprocessableEntity, connectors.InstallReview(v))
	}
	if view.Lifecycle != nil || view.LastLifecycle != nil {
		return lifecycleDrawer(c, view.ID)
	}
	done := connectors.InstalledView{Total: installSteps, Title: "Update", Message: "Updated to " + view.Version + "."}
	return respond.HTML(c, http.StatusOK, connectors.InstallDone(done))
}
