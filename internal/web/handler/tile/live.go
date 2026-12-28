package tile

import (
	"context"
	"errors"
	"hash/fnv"
	"strconv"
	"time"

	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	ui "github.com/FyrmForge/stackr/internal/ui/drawer/tile"
	"github.com/FyrmForge/stackr/internal/web/render"
)

// statusWord is the word the drawer draws (Word, Was) and the stream compares:
// the status word, plus "/paused" while a cron holds its schedule. Empty when
// there is no word, so the drawer sends no was.
func statusWord(st service.TileStatus) string {
	if st.Word == "" {
		return ""
	}
	if st.Paused {
		return st.Word + "/paused"
	}
	return st.Word
}

// LiveEvery is how often an open drawer's stream reads the tile again (the
// canvas stream's pace: a read asks Docker).
var LiveEvery = 3 * time.Second

// GET …/-/tiles/:tile/live[?tab=status]: the open drawer's one stream (the
// drawer frame holds the connection). One event per region:
// every region once at connect, then only when its markup changes. The
// header's are "actions" (the buttons) and "held" (the chip of closed
// addresses; both come with the first read, so a hold that began between
// the draw and the connect is not lost), plus "word" when the status word or
// pause changes, which draws the drawer again for its badge; with tab=status
// the Status tab's (status, lastjob, urls, access) ride along.
func (h *handler) Live(c *echo.Context) error {
	render.HoldRights(c, "tile.write", "domain.write", "node.manage")
	t, env, b := *tileOf(c), render.EnvURL(c), base(c)
	withStatus := c.QueryParam("tab") == "status"
	withDomains := c.QueryParam("tab") == "settings" && !runKind(t.Kind)
	v := ui.View{Kind: t.Kind, Name: t.Name, Base: b, ReadOnly: !can(c, "tile.write"), Rebuild: service.Rebuildable(t)}
	sent := map[string]stream.HTML{}
	var last time.Time
	word := c.QueryParam("was") // the word the drawer drew: a change since then is sent at once
	return stream.Watch(c, func(ctx context.Context) ([]stream.Msg, error) {
		if time.Since(last) < LiveEvery {
			return nil, nil
		}
		last = time.Now()
		st, err := h.orch.TileStatus(ctx, t.ID)
		if err != nil {
			if ctx.Err() != nil {
				return nil, err
			}
			if errors.Is(err, errs.ErrNotFound) { // deleted: the page asks again and gets the 404
				return nil, stream.ErrEnd
			}
			return nil, nil // a failed read (a switchover, a node away) keeps the last view; the next poll tries again
		}
		var out []stream.Msg
		v.Status, v.Stopped, v.Paused = st.Word, st.Word == "stopped", st.Paused
		v.Held = h.orch.HeldCount(t.ID)
		regions, order := map[string]templ.Component{"actions": ui.LiveActions(v), "held": ui.LiveHeld(v)}, []string{"actions", "held"}
		w := statusWord(st)
		if word != "" && w != word {
			out = append(out, stream.Msg{Name: "word", Body: stream.HTML(w)})
		}
		word = w
		if withStatus {
			sv, err := h.statusOf(ctx, c, env, b, t, st)
			if err != nil {
				return nil, err
			}
			regions["status"], regions["lastjob"] = ui.LiveStatus(v, sv), ui.LiveJob(v, sv)
			regions["urls"], regions["access"] = ui.LiveURLs(v, sv), ui.LiveAccess(sv)
			order = append(order, "status", "lastjob", "urls", "access")
		}
		if withDomains {
			// Only a marker goes out: the region reads itself again (a guarded
			// read that waits while an editor is open), so what changes is
			// told by a hash of the rows as they would draw now.
			if rows, err := h.domainRowsOf(c, t); err == nil {
				body, err := render.Event(ctx, ui.LiveDomains(v, ui.DomainsView{Rows: rows, Admin: isAdmin(c)}))
				if err != nil {
					return nil, err
				}
				sum := fnv.New64a()
				_, _ = sum.Write([]byte(body))
				if cuts, err := h.orch.RenameCutsSite(ctx, t); err == nil && cuts { // the rename hint rides on this marker
					_, _ = sum.Write([]byte("|rename-cuts"))
				}
				mark := stream.HTML(strconv.FormatUint(sum.Sum64(), 16))
				if was, ok := sent["domains"]; !ok || was != mark {
					sent["domains"] = mark
					out = append(out, stream.Msg{Name: "domains", Body: mark})
				}
			} else if ctx.Err() != nil {
				return nil, err
			}
		}
		for _, name := range order {
			body, err := render.Event(ctx, regions[name])
			if err != nil {
				return nil, err
			}
			if was, ok := sent[name]; !ok || was != body {
				sent[name] = body
				out = append(out, stream.Msg{Name: name, Body: body})
			}
		}
		return out, nil
	})
}
