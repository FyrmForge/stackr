package webtest

import (
	"encoding/json"
	"net/url"
	"slices"
	"strings"
	"testing"

	"golang.org/x/net/html"
)

// Post is a request as the browser would send it: where, and the fields.
type Post struct {
	Path    string
	Form    url.Values
	Refused bool // the form is drawn marked as still to save (data-refused)
}

// YesOf is the post of the yes in body's open Ask dialog, as htmx sends it:
// the fields of the form the dialog sits in, then the dialog's hx-vals over
// them. A dialog that is not open fails the test.
func YesOf(t *testing.T, body string) Post {
	t.Helper()
	root := parse(t, body)
	var wrap *html.Node
	walk(root, func(n *html.Node) bool {
		if n.Data == "div" && attr(n, "hx-trigger") == "confirmed" && hasChild(n, "confirm-dialog", "open") {
			wrap = n
			return false
		}
		return true
	})
	if wrap == nil {
		t.Fatalf("no open ask dialog in\n%s", body)
	}
	p := Post{Path: attr(wrap, "hx-post"), Form: url.Values{}}
	for f := wrap.Parent; f != nil; f = f.Parent {
		if f.Data == "form" {
			p.Form = controls(f)
			break
		}
	}
	if v := attr(wrap, "hx-vals"); v != "" {
		var m map[string]string
		if err := json.Unmarshal([]byte(v), &m); err != nil {
			t.Fatalf("hx-vals %q: %v", v, err)
		}
		for k, s := range m {
			p.Form.Set(k, s)
		}
	}
	return p
}

// FormAt is the form that posts to path (query ignored) in body: where its
// own save posts and the fields it holds, what a click on it would send.
func FormAt(t *testing.T, body, path string) Post {
	t.Helper()
	var out *Post
	walk(parse(t, body), func(n *html.Node) bool {
		if n.Data == "form" && strings.SplitN(attr(n, "hx-post"), "?", 2)[0] == path {
			out = &Post{Path: attr(n, "hx-post"), Form: controls(n), Refused: has(n, "data-refused")}
			return false
		}
		return true
	})
	if out == nil {
		t.Fatalf("no form posting to %s in\n%s", path, body)
	}
	return *out
}

func parse(t *testing.T, s string) *html.Node {
	t.Helper()
	n, err := html.Parse(strings.NewReader(s))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func walk(n *html.Node, f func(*html.Node) bool) bool {
	if n.Type == html.ElementNode && !f(n) {
		return false
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if !walk(c, f) {
			return false
		}
	}
	return true
}

func attr(n *html.Node, k string) string {
	for _, a := range n.Attr {
		if a.Key == k {
			return a.Val
		}
	}
	return ""
}

func has(n *html.Node, k string) bool {
	return slices.ContainsFunc(n.Attr, func(a html.Attribute) bool { return a.Key == k })
}

func hasChild(n *html.Node, tag, a string) bool {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode && c.Data == tag && has(c, a) {
			return true
		}
	}
	return false
}

// controls are the successful controls of form f: named, not disabled, a
// box or radio only when ticked, a select by its selected option (the first
// when none is marked), and not the dialog's own fields.
func controls(f *html.Node) url.Values {
	out := url.Values{}
	walk(f, func(n *html.Node) bool {
		name := attr(n, "name")
		if name == "" || has(n, "disabled") {
			return true
		}
		switch n.Data {
		case "input":
			switch strings.ToLower(attr(n, "type")) {
			case "checkbox", "radio":
				if has(n, "checked") {
					out.Add(name, valueOr(n, "on"))
				}
			case "submit", "button", "file", "image", "reset":
			default:
				out.Add(name, attr(n, "value"))
			}
		case "textarea":
			out.Add(name, text(n))
		case "select":
			var first *html.Node
			picked := false
			walk(n, func(o *html.Node) bool {
				if o.Data != "option" {
					return true
				}
				if first == nil {
					first = o
				}
				if has(o, "selected") {
					out.Add(name, valueOf(o))
					picked = true
				}
				return true
			})
			if !picked && first != nil {
				out.Add(name, valueOf(first))
			}
		}
		return true
	})
	return out
}

func valueOr(n *html.Node, d string) string {
	if has(n, "value") {
		return attr(n, "value")
	}
	return d
}

func valueOf(o *html.Node) string {
	if has(o, "value") {
		return attr(o, "value")
	}
	return strings.TrimSpace(text(o))
}

func text(n *html.Node) string {
	var b strings.Builder
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.TextNode {
			b.WriteString(c.Data)
		}
	}
	return b.String()
}
