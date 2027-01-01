package env

import (
	"cmp"
	"context"
	"errors"
	"time"

	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/ui/drawer/instance"
	"github.com/FyrmForge/stackr/internal/ui/drawer/slice"
	"github.com/FyrmForge/stackr/internal/web/render"
)

// GET …/-/instances/:tile/live[?tab=slices]: the open drawer's one stream
// (the drawer frame holds the connection). One event per region: every region
// once at connect, then only when its markup changes. The header's is
// "actions" (the buttons), plus "word" when the status word changes, which
// draws the drawer again for its badge. With tab=slices (Overview) the
// overview's regions ride along: postgres reads them all (shared among
// viewers), another engine only its endpoint, slices and last job.
func (h *handler) InstanceLive(c *echo.Context) error {
	render.HoldRights(c, "tile.write", "placement.write", "node.manage")
	s, by := scope(c), middleware.Principal(c)
	canAdd := can(c, s, "placement.write")
	envURL := render.EnvURL(c)
	v := instance.View{Name: s.Tile.Name, Base: envURL + "/-/instances/" + s.Tile.Slug, ReadOnly: !can(c, s, "tile.write")}
	overview := instance.Tab(c.QueryParam("tab")) == instance.Tabs[0]
	m, _, err := h.orch.InstanceSlices(c.Request().Context(), s.Tile.ID)
	if err != nil {
		return middleware.HTTPError(err)
	}
	// the postgres Overview bundle goes on Replicas, as in instance: split it
	// before an engine wants only part of it
	eng, _ := service.DescribeInstance(m)
	v.Imported = m.OperatorRevisionID != nil
	regions := []struct {
		name string
		part func(instance.View, instance.OverviewView) templ.Component
	}{
		{"overview", instance.LiveOverview}, {"slices", instance.LiveSlices},
		{"pooler", instance.LivePooler}, {"members", instance.LiveMembers},
		{"failover", instance.LiveFailover}, {"sync", instance.LiveSync},
		{"job", instance.LiveJob}, {"extensions", instance.LiveExtensions},
	}
	settings := instance.Tab(c.QueryParam("tab")) == "settings"
	sent := map[string]stream.HTML{}
	fails := map[string]int{}
	var last time.Time
	word := c.QueryParam("was") // the word the drawer drew: a change since then is sent at once
	var busy string
	var busySeen bool
	return stream.Watch(c, func(ctx context.Context) ([]stream.Msg, error) {
		if time.Since(last) < LiveEvery {
			return nil, nil
		}
		last = time.Now()
		var o instance.OverviewView
		if overview && eng.Replicas {
			if o, err = h.overviewOf(ctx, s, by, canAdd, envURL); err != nil {
				return nil, err // deleted, or the viewer left before a read began
			}
		} else {
			if o, err = h.headOf(ctx, c, overview); err != nil { // a deleted tile ends the stream
				return nil, err
			}
		}
		var out []stream.Msg
		send := func(name string, part templ.Component) error {
			body, err := render.Event(ctx, part)
			if err != nil {
				return err
			}
			if b, ok := sent[name]; !ok || b != body {
				sent[name] = body
				out = append(out, stream.Msg{Name: name, Body: body})
			}
			return nil
		}
		if eng.Extensions { // the header's chip rides the actions region
			v.ExtUpdates = 0
			if u := h.orch.PGExtUpdatesFor(ctx, s.Tile.ID); u != nil {
				v.ExtUpdates = len(u.Changes)
			}
		}
		if _, bad := o.Unread["job"]; o.Word != "" && !bad {
			v.Status, v.Running = o.Word, o.Word == "running" || o.Word == "starting"
			if word != "" && o.Word != word {
				out = append(out, stream.Msg{Name: "word", Body: stream.HTML(o.Word)})
			}
			word = o.Word
			if err := send("actions", instance.LiveActions(v)); err != nil {
				return nil, err
			}
		}
		// The Settings tab's Extensions row draws the drawer again when a
		// change starts or ends (event extbusy; a body is needed, the
		// browser drops an empty event).
		if settings && eng.Extensions {
			// the plan job's end changes the stored plan; the region
			// follows it (sent once at connect, then on change)
			if err := send("extplan", instance.LiveExtPlan(v, h.planView(ctx, s.Tile.ID))); err != nil {
				return nil, err
			}
			if ph, err := h.orch.PGExtBusy(ctx, s.Tile.ID); err == nil { // the cursor only: no query of the server
				if err := send("extupd", instance.LiveExtUpdates(v, extUpdateLines(h.orch.PGExtUpdatesFor(ctx, s.Tile.ID)), ph != "")); err != nil {
					return nil, err
				}
				if busySeen && ph != busy {
					out = append(out, stream.Msg{Name: "extbusy", Body: stream.HTML(cmp.Or(ph, "done"))})
				}
				busy, busySeen = ph, true
			}
		}
		if !overview {
			return out, nil
		}
		if eng.Extensions {
			o = h.extsOf(ctx, s.Tile.ID, o)
		}
		for _, r := range regions {
			// a failed read keeps the last good markup until it has
			// failed unreadAfter times running
			if _, bad := o.Unread[r.name]; bad {
				if fails[r.name]++; fails[r.name] < unreadAfter {
					continue
				}
			} else {
				fails[r.name] = 0
			}
			if err := send(r.name, r.part(v, o)); err != nil {
				return nil, err
			}
		}
		return out, nil
	})
}

// headOf is what a stream needs without the postgres overview: the status
// word and last job, and with overview the endpoint and slices.
func (h *handler) headOf(ctx context.Context, c *echo.Context, overview bool) (instance.OverviewView, error) {
	s := scope(c)
	o := instance.OverviewView{Unread: map[string]string{}}
	if st, err := h.orch.TileStatus(ctx, s.Tile.ID); err != nil {
		if errors.Is(err, errs.ErrNotFound) { // deleted: the page asks again and gets the 404
			return o, stream.ErrEnd
		}
		o.Unread["job"] = unreadReason(err)
	} else {
		o.Word = st.Word
		if st.LastJob != nil {
			j := render.JobView(render.EnvURL(c), *st.LastJob)
			o.Job, o.JobWhen = &j, st.LastJob.CreatedAt
		}
	}
	if overview {
		if m, ps, err := h.orch.InstanceSlices(ctx, s.Tile.ID); err != nil {
			o.Unread["overview"], o.Unread["slices"] = unreadReason(err), unreadReason(err)
		} else {
			nouns, err := h.orch.InstanceNouns(ctx, s.Tile.ID)
			if err != nil {
				o.Unread["slices"] = unreadReason(err)
			}
			o.Endpoint, o.AdminUser, o.Slices = m.Endpoint, m.AdminUser, sliceRows(s, ps, nouns)
		}
	}
	return o, nil
}

// sliceWordLive is SliceLive for an imported engine's slice: one event,
// "word" (it draws the drawer again), when sliceKey is no longer the one drawn.
func (h *handler) sliceWordLive(c *echo.Context, was string) error {
	id := scope(c).Tile.ID
	var last time.Time
	return stream.Watch(c, func(ctx context.Context) ([]stream.Msg, error) {
		if time.Since(last) < LiveEvery {
			return nil, nil
		}
		last = time.Now()
		sv, err := h.orch.SliceOf(ctx, id)
		if errors.Is(err, errs.ErrNotFound) {
			return nil, stream.ErrEnd
		}
		if err != nil { // a failed read is asked again
			return nil, nil
		}
		var words service.SliceWords
		if c.QueryParam("tab") != "settings" {
			words, err = h.orch.SliceWords(ctx, id)
		}
		if err != nil || sliceKey(sv, words) == was {
			return nil, nil
		}
		was = sliceKey(sv, words)
		return []stream.Msg{{Name: "word", Body: stream.HTML(was)}}, nil
	})
}

// GET …/-/slices/:tile/live: a postgres slice's open drawer stream (Overview
// holds the connection). One event, extensions: what its database has,
// sent once at connect and again only when its markup changes. A failed
// read keeps the last good markup until it has failed unreadAfter times
// running.
func (h *handler) SliceLive(c *echo.Context) error {
	if was := c.QueryParam("was"); was != "" {
		return h.sliceWordLive(c, was)
	}
	id := scope(c).Tile.ID
	var sent stream.HTML
	var last time.Time
	fails := 0
	return stream.Watch(c, func(ctx context.Context) ([]stream.Msg, error) {
		if time.Since(last) < LiveEvery {
			return nil, nil
		}
		last = time.Now()
		ev, err := h.orch.SliceExtensions(ctx, id)
		if err != nil {
			if errors.Is(err, errs.ErrNotFound) { // deleted, as in headOf
				return nil, stream.ErrEnd
			}
			if fails++; fails < unreadAfter {
				return nil, nil
			}
		} else {
			fails = 0
		}
		body, err := render.Event(ctx, slice.LiveExtensions(slice.View{Ext: sliceExtView(ev, err)}))
		if err != nil {
			return nil, err
		}
		if body == sent {
			return nil, nil
		}
		sent = body
		return []stream.Msg{{Name: "extensions", Body: body}}, nil
	})
}
