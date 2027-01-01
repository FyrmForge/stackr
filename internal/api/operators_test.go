package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
)

// The outside operators over HTTP, as an admin: review, import, show, share,
// remove. The registry is a fake: the tag tinykv:1.0.0 resolves to one digest.
func TestOperatorsOverHTTP(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	w := newWorld(t, service.WithOutsideRegistry(func(_ context.Context, ref, _, _ string) (string, error) {
		if ref == "docker.io/example/tinykv:1.0.0" {
			return digest, nil
		}
		return "", errors.New("not found")
	}))
	yaml := strings.Join([]string{
		"contract: 1", "name: tinykv", "label: TinyKV", "description: A small key value store.", `version: "1.0.0"`,
		"image: docker.io/example/tinykv:1.0.0", "port: 6390", "volumes:", "  - /data", "restart: unless-stopped",
		"slices:", "  noun: database", "  first: 1", "  max: 63",
		"actions:", "  ready:", "    script: |", "      exec tinykv-ping",
		"  slice_ensure:", "    command: [tinykv-op, slice-ensure]",
		"  slice_drop:", "    command: [tinykv-op, slice-drop]",
		"  grant_ensure:", "    command: [tinykv-op, grant-ensure]", "    secrets: stdin",
		"  grant_drop:", "    command: [tinykv-op, grant-drop]",
		"outputs:", "  url:", "    value: tinykv://{user}:{password}@{host}:{port}/{slot}", "",
	}, "\n")

	code, body := w.do(t, w.admin, http.MethodPost, "/admin/operators/review", mustJSON(t, map[string]string{"yaml": yaml, "source": "paste"}))
	if code != http.StatusOK {
		t.Fatalf("review = %d %s", code, body)
	}
	rv := decode(t, body)
	if rv["name"] != "tinykv" || rv["digest"] != digest || rv["source"] != "paste" {
		t.Fatalf("review = %s", body)
	}

	imp := map[string]any{"yaml": rv["yaml"], "hash": rv["hash"], "digest": rv["digest"], "source": rv["source"]}
	code, body = w.do(t, w.admin, http.MethodPost, "/admin/operators", mustJSON(t, imp))
	if code != http.StatusOK || decode(t, body)["revision"] != float64(1) {
		t.Fatalf("import = %d %s", code, body)
	}

	code, body = w.do(t, w.admin, http.MethodGet, "/admin/operators/tinykv", "")
	if code != http.StatusOK {
		t.Fatalf("show = %d %s", code, body)
	}
	cur := decode(t, body)["current"].(map[string]any)
	if cur["name"] != "tinykv" || len(cur["actions"].([]any)) != 5 {
		t.Fatalf("show current = %s", body)
	}
	code, body = w.do(t, w.admin, http.MethodGet, "/admin/operators/tinykv?revision=1", "")
	if code != http.StatusOK || decode(t, body)["shown"] == nil {
		t.Fatalf("show revision = %d %s", code, body)
	}
	if code, _ = w.do(t, w.admin, http.MethodGet, "/admin/operators/tinykv?revision=x", ""); code != http.StatusBadRequest {
		t.Fatalf("bad revision = %d, want 400", code)
	}

	code, body = w.do(t, w.admin, http.MethodPut, "/admin/operators/tinykv/sharing", mustJSON(t, map[string]any{"org_ids": []string{"acme"}}))
	if code != http.StatusOK {
		t.Fatalf("share = %d %s", code, body)
	}
	if slugs := decode(t, body)["org_slugs"].([]any); len(slugs) != 1 || slugs[0] != "acme" {
		t.Fatalf("share by slug = %s", body)
	}

	code, body = w.do(t, w.admin, http.MethodDelete, "/admin/operators/tinykv", "")
	if code != http.StatusNoContent {
		t.Fatalf("remove = %d %s", code, body)
	}
	if code, _ = w.do(t, w.admin, http.MethodGet, "/admin/operators/tinykv", ""); code != http.StatusNotFound {
		t.Fatalf("show after remove = %d, want 404", code)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func decode(t *testing.T, body string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("not JSON: %v: %s", err, body)
	}
	return m
}

// Two admins review different revisions of one operator. Only the one that
// reviewed the revision that runs now may approve the next one.
func TestOperatorUpdateNeedsReviewedRevision(t *testing.T) {
	digest := func(v string) string {
		return "sha256:" + strings.Repeat(map[string]string{"1.0.0": "a", "1.1.0": "b", "1.2.0": "c"}[v], 64)
	}
	w := newWorld(t, service.WithOutsideRegistry(func(_ context.Context, ref, _, _ string) (string, error) {
		for _, v := range []string{"1.0.0", "1.1.0", "1.2.0"} {
			if ref == "docker.io/example/tinykv:"+v {
				return digest(v), nil
			}
		}
		return "", errors.New("not found")
	}))
	file := func(v string) string {
		return strings.Join([]string{
			"contract: 1", "name: tinykv", "label: TinyKV", "description: A small key value store.", `version: "` + v + `"`,
			"image: docker.io/example/tinykv:" + v, "port: 6390", "volumes:", "  - /data", "restart: unless-stopped",
			"slices:", "  noun: database", "  first: 1", "  max: 63",
			"actions:", "  ready:", "    script: |", "      exec tinykv-ping",
			"  slice_ensure:", "    command: [tinykv-op, slice-ensure]",
			"  slice_drop:", "    command: [tinykv-op, slice-drop]",
			"  grant_ensure:", "    command: [tinykv-op, grant-ensure]", "    secrets: stdin",
			"  grant_drop:", "    command: [tinykv-op, grant-drop]",
			"outputs:", "  url:", "    value: tinykv://{user}:{password}@{host}:{port}/{slot}", "",
		}, "\n")
	}
	review := func(v string) map[string]any {
		t.Helper()
		code, body := w.do(t, w.admin, http.MethodPost, "/admin/operators/review", mustJSON(t, map[string]string{"yaml": file(v), "source": "paste"}))
		if code != http.StatusOK {
			t.Fatalf("review %s = %d %s", v, code, body)
		}
		return decode(t, body)
	}
	importIn := func(rv map[string]any, update bool, current any) (int, string) {
		t.Helper()
		imp := map[string]any{"yaml": rv["yaml"], "hash": rv["hash"], "digest": rv["digest"], "source": rv["source"], "update": update}
		if current != nil {
			imp["current_revision"] = current
		}
		return w.do(t, w.admin, http.MethodPost, "/admin/operators", mustJSON(t, imp))
	}

	if code, body := importIn(review("1.0.0"), false, nil); code != http.StatusOK {
		t.Fatalf("import = %d %s", code, body)
	}
	a, b := review("1.1.0"), review("1.2.0")
	if a["current_revision"] != float64(1) || b["current_revision"] != float64(1) {
		t.Fatalf("reviews current = %v, %v, want 1", a["current_revision"], b["current_revision"])
	}
	if code, body := importIn(a, true, a["current_revision"]); code != http.StatusOK || decode(t, body)["revision"] != float64(2) {
		t.Fatalf("first approval = %d %s", code, body)
	}
	for _, cur := range []any{b["current_revision"], nil} {
		if code, body := importIn(b, true, cur); code != http.StatusConflict {
			t.Fatalf("update with current %v = %d %s, want 409", cur, code, body)
		}
	}
	b = review("1.2.0")
	if code, body := importIn(b, true, b["current_revision"]); code != http.StatusOK || decode(t, body)["revision"] != float64(3) {
		t.Fatalf("second approval = %d %s", code, body)
	}
}
