package admin_test

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/web/webtest"
)

// seedCheck records a finished disk-check job for node.
func seedCheck(t *testing.T, s *webtest.Site, jobID, node, state, errText string, ended time.Time) {
	t.Helper()
	mk := reflect.ValueOf(s.Store.Jobs.Create)
	j := reflect.New(mk.Type().In(1)).Elem()
	j.FieldByName("ID").SetString(jobID)
	j.FieldByName("Kind").SetString("disk-check")
	j.FieldByName("State").SetString(state)
	j.FieldByName("Error").SetString(errText)
	j.FieldByName("Payload").SetString(`{"node_id":"` + node + `"}`)
	j.FieldByName("CreatedAt").Set(reflect.ValueOf(ended))
	j.FieldByName("FinishedAt").Set(reflect.ValueOf(&ended))
	if out := mk.Call([]reflect.Value{reflect.ValueOf(t.Context()), j}); !out[0].IsNil() {
		t.Fatal(out[0].Interface())
	}
}

// A failed Check disk is told in the strip; a later pass, or a failure from
// before the problem began, is not.
func TestNodeDiskStripShowsTheLastFailedCheck(t *testing.T) {
	s := webtest.New(t)
	root := s.Session(t, s.User(t, "root@x.test", true))
	id := diskNode(t, s)
	addedDisk(t, s, root, id, "/data")
	d, err := s.Store.NodeDisks.GetByNode(t.Context(), id)
	must(t, err)
	must(t, s.Store.Settings.Set(t.Context(), "diskerroring."+d.ID, "1"))
	page := func() string { return s.As(t, root, "GET", "/-/admin/nodes/"+id, nil).Body.String() }
	const msg = "The disk still gives I/O errors. Fix it, then check again."

	if strings.Contains(page(), "Last check") {
		t.Fatal("a line without any check")
	}
	now := time.Now().Add(-time.Minute)
	seedCheck(t, s, "c1", id, "failed", msg, now)
	has(t, "failed check", page(), "Last check at "+now.Format("15:04")+": "+msg)

	// a failure that ended before the disk's problem began is not about it
	setSince := func(at time.Time) {
		row := fmt.Sprintf(`{"since":%q}`, at.Format(time.RFC3339))
		must(t, s.Store.Settings.Set(t.Context(), "problem.diskmissing."+id, row))
	}
	d.State = "missing"
	must(t, s.Store.NodeDisks.Update(t.Context(), d))
	setSince(time.Now())
	if strings.Contains(page(), "Last check") {
		t.Error("an old failure shown for a newer problem")
	}
	setSince(time.Now().Add(-time.Hour))
	has(t, "problem older than the check", page(), "Last check at")

	seedCheck(t, s, "c2", id, "done", "", time.Now())
	if strings.Contains(page(), "Last check") {
		t.Error("a pass left the failure line")
	}
}
