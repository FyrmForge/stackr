package admin_test

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

// The row of an installed Tailscale with no connection shows the upgrade from
// the click on, before its run is queued too, and why it failed.
func TestAdminUnconnectedTailscaleShowsTheUpgrade(t *testing.T) {
	old := stream.PollEvery
	stream.PollEvery = 10 * time.Millisecond
	t.Cleanup(func() { stream.PollEvery = old })
	synctest.Test(t, func(t *testing.T) {
		s := webtest.NewWith(t, nil, func(c *service.Config) { c.TailscaleImage = tsRef + "@" + servicetest.Digest("b") })
		x := s.Connectors(t)
		x.Release(tsRef, servicetest.Digest("a"), legacyTSManifest(t))
		x.Release(tsRef, servicetest.Digest("b"), legacyTSManifest(t))
		root := s.Session(t, s.User(t, "root@x.test", true))
		do := func(method, path string, form url.Values) (int, string) {
			rec := s.As(t, root, method, path, form)
			return rec.Code, rec.Body.String()
		}
		if code, body := tsPick(t, do); code != http.StatusOK {
			t.Fatalf("pick: %d %s", code, body)
		}
		ctx := context.Background()
		rows, err := s.Store.ConnectorInstalls.ListAll(ctx)
		must(t, err)
		in := rows[0]
		in.Digest = servicetest.Digest("a")
		must(t, s.Store.ConnectorInstalls.Update(ctx, in))
		// no outbound access while active: a sick start fails for certain and rolls back
		x.Release(tsRef, servicetest.Digest("b"), []byte(strings.Replace(string(bundledTSManifest(t)),
			"permissions: [storage, public_internet, private_listener]", "permissions: [storage, private_listener]", 1)))

		started, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		x.OnCopy(func() {
			once.Do(func() { close(started) })
			<-release
		})
		review := "/-/admin/connectors/installs/" + in.ID + "/update/review"
		code, body := do("GET", review, nil)
		if code != http.StatusOK {
			t.Fatalf("review: %d %s", code, body)
		}
		form := reviewForm(body)
		done := make(chan string, 1)
		go func() {
			code, body := do("POST", "/-/admin/connectors/installs/"+in.ID+"/update/apply", form)
			done <- http.StatusText(code) + " " + body
		}()
		select {
		case <-started:
		case got := <-done:
			t.Fatalf("the upgrade never copied the image: %s", got)
		case <-time.After(20 * time.Second):
			t.Fatal("the upgrade never copied the image")
		}
		_, list := do("GET", "/-/admin/connectors", nil)
		drawn := streamURL(t, list, "/-/admin/connectors/live?was=")
		tsHas(t, list, "Updating", ">Installation</button>")
		tsLacks(t, list, "Setup not finished", ">Finish setup</button>", "/update/review")
		// the new image never answers: the run rolls back
		x.Sick(func(image string) bool { return strings.HasSuffix(image, "@"+servicetest.Digest("b")) })
		close(release)
		<-done
		for range 500 {
			st, err := s.Orch.TailscaleUpdateState(ctx)
			must(t, err)
			// failed shows for a moment before the rollback is queued: wait for its end
			if st.Err != "" && !st.Blocked {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		// the page drawn while it ran is told by its stream
		if got := s.StreamAs(t, root, drawn, nil); !strings.Contains(got, "event: connectors\n") {
			t.Errorf("the run ended and the stream said nothing:\n%s", got)
		}
		_, list = do("GET", "/-/admin/connectors", nil)
		tsHas(t, list, "The previous connector version and local state were restored.", ">Installation</button>")
		tsLacks(t, list, "Updating")
	})
}
