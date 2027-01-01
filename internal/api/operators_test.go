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
