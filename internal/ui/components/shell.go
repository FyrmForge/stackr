package components

import (
	"context"
	"encoding/json"
	"strings"
	"time"
	"unicode"

	"github.com/a-h/templ"
)

// Shell is what the layout needs: built once per request by render.Page
// from the URL and the principal, never by a page.
type Shell struct {
	Title   string
	CSRF    string // sent on every htmx request as X-CSRF-Token
	User    string // signed-in email; "" = anonymous
	Crumbs  []Link // org / stack / env / tile, from the URL
	Nav     []Link // top-level sections; Active marks the one the URL is in
	Admin   bool   // the rail links to Server settings
	AdminOn bool   // the page is Server settings: its rail icon is active
	// Waiting is the badge on the admin icon: stacks with a request for
	// elevated access open. 0 = none (and always 0 for a non-admin).
	Waiting int
	// NodeDown is the offline banner on an env or tile page whose node is
	// down: the whole sentence, "" = none.
	NodeDown string
	// BannersURL is where the header banners refetch themselves ("" = static).
	BannersURL string
	// WaitingYou is the top bar's count of what waits on the viewer; the Waiting
	// link shows when Nav holds /-/waiting. PollBanners: the banners poll is
	// being answered, which also carries that count.
	WaitingYou  int
	PollBanners bool
	// PushFailed is the env page's line after its stack's last push failed;
	// nil = none.
	PushFailed *PushFailView
	// Lines is the env page's work in progress: the push building, the value
	// a job waits for; nil = none.
	Lines []LiveLine
	// Stopped is the env page's line after its last promote failed; nil = none.
	Stopped *StopView
	// Upgrading is the panel upgrade banner: jobs queue until it is done.
	Upgrading bool
	// MoveIngress is the banner's link when it is the env's ingress that is
	// down: the env's Placement tab, where its ingress moves.
	MoveIngress string
	// OpenNodes is the banner's link for an admin when the env's own node is
	// down: the Nodes tab.
	OpenNodes string
	// Problems is the admin's problem banner, worst first; nil = none (and
	// always nil for a non-admin). ProblemsMore is where "and N more" goes.
	Problems     []Problem
	ProblemsMore string
	Flash        Flash
	// EnvColor is the URL's env hue (one of EnvColors): the top bar's band
	// and the env crumb's dot. "" = no env, or no hue picked.
	EnvColor string
	// Envs is the env crumb's picker: the stack's envs, each with its hue.
	// Empty = a plain crumb.
	Envs []Link
	// Settings is the drawer GET the bar's "Settings" opens (the level's
	// own card); "" = no link.
	Settings string
	// SettingsPush is the page URL with that drawer open (?drawer=&tab=),
	// pushed so a reload or Back keeps it.
	SettingsPush string
	// Actions is the top bar's right side (a canvas's create buttons);
	// nil = none. It shows only where the bar does (Crumbs or Heading set).
	Actions templ.Component
	// Heading and Sub are the bar's title on a page with no crumbs (home's
	// Organizations, Cluster); "" = no bar there.
	Heading, Sub string
	// Drawer is the drawer body a fresh load of ?drawer=&tab= opens with;
	// nil = closed. Tab is the ?tab= it shows.
	Drawer templ.Component
	Tab    string
	// Theme is the viewer's users.theme: light or dark pin the look, system
	// leaves it to the OS. "" = read it off the context (the error page).
	Theme string
	// TimeZone is the viewer's users.time_zone, <body data-tz> for <local-time>:
	// "" = the browser's, else an IANA name.
	TimeZone string
	// LiveWS puts data-live-ws on <body>: the streams ride the shared live
	// sockets. false = STACKR_LIVE=sse, every stream on EventSource.
	LiveWS bool
}

type themeKey struct{}

// WithTheme leaves the viewer's theme on ctx, where the error page (hamr
// renders it with no request) still finds it: v0's ThemeContext.
func WithTheme(ctx context.Context, theme string) context.Context {
	return context.WithValue(ctx, themeKey{}, theme)
}

type liveSSEKey struct{}

// WithLiveSSE marks a request whose panel runs STACKR_LIVE=sse: no live
// socket, every stream stays on EventSource. Off is the zero value.
func WithLiveSSE(ctx context.Context) context.Context {
	return context.WithValue(ctx, liveSSEKey{}, true)
}

// LiveSSE reports whether WithLiveSSE marked the request.
func LiveSSE(ctx context.Context) bool {
	v, _ := ctx.Value(liveSSEKey{}).(bool)
	return v
}

type reqKey struct{}

type reqInfo struct{ ID, CSRF string }

// WithRequest leaves the request id and CSRF token on ctx for the error
// page, which hamr renders with no request: it shows the id and its Log out
// needs the token.
func WithRequest(ctx context.Context, id, csrf string) context.Context {
	return context.WithValue(ctx, reqKey{}, reqInfo{id, csrf})
}

// themeClass is v0's class on <html>: "dark", "light", or "" for no class,
// which hands the look to prefers-color-scheme (system, signed out).
func themeClass(ctx context.Context, theme string) string {
	if theme == "" {
		theme, _ = ctx.Value(themeKey{}).(string)
	}
	if theme == "light" || theme == "dark" {
		return theme
	}
	return ""
}

// Link is one navigation target.
type Link struct {
	Label  string
	Href   string
	Active bool
	Color  string // an env link's hue; "" = none
}

// Problem is one line of the problem banner. Href is where it is fixed.
type Problem struct {
	Critical bool
	Message  string
	Since    time.Time
	Href     string
	LinkText string

	Key        string
	Name       string    // a group member's label
	Members    []Problem // a group's problems
	NextTry    time.Time
	Trying     bool
	Waiting    bool
	CanRetry   bool
	CanDismiss bool
	Area       string // Overview: the section it belongs to
	Swap       bool   // Href is a page of Server settings: swap #main
}

// problemsShown is how many lines the banner draws before "and N more".
const problemsShown = 3

func shownProblems(ps []Problem) []Problem { return ps[:min(len(ps), problemsShown)] }

func moreProblems(ps []Problem) int { return max(len(ps)-problemsShown, 0) }

// problemsTone is the banner's colours: the worst problem's.
func problemsTone(ps []Problem) string {
	for _, p := range ps {
		if p.Critical {
			return "border-rw-danger/40 bg-rw-danger/10"
		}
	}
	return "border-rw-warn/40 bg-rw-warn/10"
}

func problemTone(p Problem) string {
	if p.Critical {
		return "text-rw-danger"
	}
	return "text-rw-warn"
}

// Flash is a one-shot message. Kind is success, error, warning or info.
type Flash struct {
	Message string
	Kind    string
}

// htmxConfig replaces the scaffold's inline script: 4xx form answers swap,
// 5xx and the rest raise htmx:responseError for <flash-toast>.
const htmxConfig = `{"responseHandling":[{"code":"204","swap":false},{"code":"[23]..","swap":true},{"code":"400","swap":true,"error":false},{"code":"422","swap":true,"error":false},{"code":"429","swap":true,"error":false},{"code":"[45]..","swap":false,"error":true}]}`

func csrfHeaders(token string) string {
	b, _ := json.Marshal(map[string]string{"X-CSRF-Token": token})
	return string(b)
}

// up is the top bar's ← target: the last crumb's parent; "" at the org,
// where v0's bar had none.
func up(crumbs []Link) string {
	if len(crumbs) < 2 {
		return ""
	}
	return crumbs[len(crumbs)-2].Href
}

// Initials picks up to two leading letters for an avatar badge: one per
// word, plus a capital inside a word ("FyrmForge" is FF). v0 avatar.templ.
func Initials(name string) string {
	var out []rune
	for _, f := range strings.Fields(name) {
		for i, r := range f {
			if i != 0 && !unicode.IsUpper(r) {
				continue
			}
			out = append(out, r)
			if len(out) == 2 {
				return strings.ToUpper(string(out))
			}
		}
	}
	if len(out) == 0 {
		return "?"
	}
	return strings.ToUpper(string(out))
}

// nav is the Nav entry for href; ok false when the viewer has none.
func (s Shell) nav(href string) (Link, bool) {
	for _, l := range s.Nav {
		if l.Href == href {
			return l, true
		}
	}
	return Link{}, false
}
