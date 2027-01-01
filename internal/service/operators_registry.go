package service

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	mflow "github.com/FyrmForge/stackr/internal/service/internal/flow/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/opfile"
	lregistry "github.com/FyrmForge/stackr/internal/service/internal/registry"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// operatorLinkWait is how long a link to an operator file may take.
const operatorLinkWait = 10 * time.Second

// outsideMu serializes the registry refresh: the stored revisions are read and
// published under it, so an older snapshot can never be published last.
var outsideMu sync.Mutex

// operatorSources are the ways a text file can come in; a link is the fourth.
var operatorSources = []string{"paste", "upload", "cli"}

// operatorBuiltin says a name belongs to an engine stackr ships. Describe also
// answers for imported engines, so the built-in list is the check.
func operatorBuiltin(name string) bool {
	return slices.Contains(mflow.Names(), name)
}

// WithOutsideRegistry swaps the registry lookup an operator's image goes
// through for fn: a tag resolves to its digest, a repo@digest is checked. Tests
// use it to fake the registry; the default asks the registry over HTTPS.
func WithOutsideRegistry(fn func(ctx context.Context, ref, user, pass string) (string, error)) Option {
	return func(o *options) {
		prev := o.setup
		o.setup = func(orch *Orchestrator) {
			if prev != nil {
				prev(orch)
			}
			orch.xinst.resolve = fn
		}
	}
}

// outsideRevisions reads every stored revision of every operator for the flow's
// registry. A revision that no longer parses is logged and left out.
func (o *Orchestrator) outsideRevisions(ctx context.Context) ([]mflow.Outside, error) {
	ops, err := o.operators.List(ctx)
	if err != nil {
		return nil, err
	}
	var out []mflow.Outside
	for _, op := range ops {
		revs, err := o.operators.Revisions(ctx, op.ID)
		if err != nil {
			return nil, err
		}
		for _, r := range revs {
			f, err := opfile.Parse([]byte(r.YAML), operatorBuiltin)
			if err != nil {
				slog.Warn("operators: stored revision does not parse, left out", "operator", op.Name, "revision", r.Number, "err", err)
				continue
			}
			out = append(out, mflow.Outside{
				Operator: op.Name, RevisionID: r.ID, Number: r.Number,
				Image: pinRef(f.Image, r.ImageDigest), File: f,
				Current: op.CurrentRevisionID != nil && *op.CurrentRevisionID == r.ID,
			})
		}
	}
	return out, nil
}

// refreshOutside replaces the flow's outside engines with every stored revision.
// The read and the publish happen under outsideMu, so two refreshes cannot
// finish in the wrong order.
func (o *Orchestrator) refreshOutside(ctx context.Context) error {
	outsideMu.Lock()
	defer outsideMu.Unlock()
	revs, err := o.outsideRevisions(ctx)
	if err != nil {
		return err
	}
	mflow.SetOutside(revs)
	return nil
}

// loadOutside is refreshOutside at boot: a failure is logged and the server
// starts without the outside engines.
func (o *Orchestrator) loadOutside(ctx context.Context) {
	if err := o.refreshOutside(ctx); err != nil {
		slog.Error("operators: outside engines not loaded", "err", err)
	}
}

// EnginesFor is the engines an org may create: the built-in ones, then the
// outside ones shared with it. An outside engine is named by its operator and
// its slice noun; the rest of its file is read by the flow, not here.
func (o *Orchestrator) EnginesFor(ctx context.Context, orgID string) ([]mflow.Info, error) {
	var out []mflow.Info
	for _, n := range mflow.Names() {
		if info, ok := mflow.Describe(n); ok {
			out = append(out, info)
		}
	}
	ops, err := o.operators.SharedWith(ctx, orgID)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(ops, func(a, b store.Operator) int { return strings.Compare(a.Name, b.Name) })
	for _, op := range ops {
		if op.CurrentRevisionID == nil {
			continue
		}
		r, err := o.operators.Revision(ctx, *op.CurrentRevisionID)
		if err != nil {
			return nil, err
		}
		f, err := opfile.Parse([]byte(r.YAML), operatorBuiltin)
		if err != nil {
			slog.Warn("operators: current revision does not parse, left out", "operator", op.Name, "err", err)
			continue
		}
		out = append(out, mflow.Info{Name: op.Name, Label: op.Label, Noun: f.Slices.Noun, Note: f.Slices.Note})
	}
	return out, nil
}

// operatorFor is the operator named name, when org may use it.
func (o *Orchestrator) operatorFor(ctx context.Context, orgID, name string) (store.Operator, error) {
	notShared := errs.Invalidf("", "%s is not shared with this organization.", name)
	op, err := o.operators.GetByName(ctx, name)
	if errors.Is(err, errs.ErrNotFound) {
		return store.Operator{}, notShared
	}
	if err != nil {
		return store.Operator{}, err
	}
	if op.AllOrgs {
		return op, nil
	}
	ids, err := o.store.OperatorOrgs.ListByOperator(ctx, op.ID)
	if err != nil {
		return store.Operator{}, err
	}
	if !slices.Contains(ids, orgID) {
		return store.Operator{}, notShared
	}
	return op, nil
}

// operatorDigest is the digest an image runs. A file that pins a digest keeps
// it: the digest must still be in the registry, and a moved tag does not matter.
// An unpinned tag resolves to the digest the tag points at now.
func (o *Orchestrator) operatorDigest(ctx context.Context, image string) (string, error) {
	_, pin, pinned := strings.Cut(image, "@")
	ref := image
	if pinned {
		ref = pinRef(image, pin)
	}
	repo, _, _ := strings.Cut(ref, "@")
	if !lregistry.ValidRef(repo) {
		return "", errs.Invalidf("image", "This is not an image reference, such as docker.io/example/tinykv:1.0.0.")
	}
	resolve := o.xinst.resolve
	if resolve == nil {
		resolve = registryDigest
	}
	d, err := resolve(ctx, ref, "", "")
	switch {
	case errors.Is(err, lregistry.ErrUnauthorized):
		return "", errs.Invalidf("image", "The registry refused the request, or the image is private.")
	case errors.Is(err, lregistry.ErrNotFound):
		return "", errs.Invalidf("image", "The registry has no such image.")
	case err != nil:
		return "", errs.Conflictf("The registry could not be reached. Try again.")
	}
	if pinned && d != pin {
		return "", errs.Invalidf("image", "The registry does not hold the digest this file pins.")
	}
	return d, nil
}

// registryDigest is the registry lookup of operatorDigest: a repo@digest is
// checked, a tag is resolved.
func registryDigest(ctx context.Context, ref, user, pass string) (string, error) {
	if repo, dg, ok := strings.Cut(ref, "@"); ok {
		if _, err := lregistry.Pinned(ctx, repo, dg, user, pass); err != nil {
			return "", err
		}
		return dg, nil
	}
	return lregistry.Digest(ctx, ref, user, pass)
}

// textSource says a text source is one of the three the API takes.
func textSource(s string) bool { return slices.Contains(operatorSources, s) }

// linkURL parses a link that can be fetched: http or https, with a host.
func linkURL(link string) (*url.URL, bool) {
	u, err := url.Parse(link)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, false
	}
	return u, true
}

// redactLink is the link without its login, token or query, the form that is
// stored and shown. It never carries what a link needs to be fetched.
func redactLink(u *url.URL) string {
	c := *u
	c.User = nil
	c.RawQuery, c.ForceQuery, c.Fragment = "", false, ""
	return c.String()
}

// storedSource is the source a stored revision keeps: a text source as given,
// or a link with its login and query removed.
func storedSource(s string) (string, error) {
	if textSource(s) {
		return s, nil
	}
	if u, ok := linkURL(s); ok {
		return redactLink(u), nil
	}
	return "", errs.Invalidf("source", "Say where the file came from: paste, upload, cli or a link.")
}

// fetchOperatorLink reads the operator file a link points at: http or https, at
// most operatorLinkWait, at most opfile.MaxSize bytes, and never a web page. The
// link may carry a login or a token; errors never say what the link was.
func fetchOperatorLink(ctx context.Context, link string) (string, error) {
	u, ok := linkURL(link)
	if !ok {
		return "", errs.Invalidf("link", "Give an http or https link to the file.")
	}
	ctx, cancel := context.WithTimeout(ctx, operatorLinkWait)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", errs.Invalidf("link", "Give an http or https link to the file.")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", errs.Conflictf("The link could not be read. Check it and try again.")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", errs.Conflictf("The link answered %d, not 200. Check it and try again.", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, opfile.MaxSize+1))
	if err != nil {
		return "", errs.Conflictf("The link could not be read. Check it and try again.")
	}
	if len(b) > opfile.MaxSize {
		return "", errs.Invalidf("link", "The file is larger than %d KB.", opfile.MaxSize>>10)
	}
	if isWebPage(resp.Header.Get("Content-Type"), b) {
		return "", errs.Invalidf("link", "The link is a web page. Give the link to the raw file.")
	}
	return string(b), nil
}

// isWebPage says a response is an HTML page, by its type or its first bytes.
func isWebPage(contentType string, body []byte) bool {
	if strings.HasPrefix(strings.ToLower(contentType), "text/html") {
		return true
	}
	head := strings.ToLower(strings.TrimLeft(string(body[:min(len(body), 64)]), " \t\r\n\ufeff"))
	return strings.HasPrefix(head, "<!doctype html") || strings.HasPrefix(head, "<html")
}
