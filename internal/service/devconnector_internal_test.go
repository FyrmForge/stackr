package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors/example"
)

type labelKind struct {
	connectors.Kind
	name, label string
}

func (k labelKind) Name() string  { return k.name }
func (k labelKind) Label() string { return k.label }

// The developer connector may take no built in name and no built in label,
// the same check an install gets.
func TestDevConnectorRefusesABuiltInLabel(t *testing.T) {
	t.Parallel()
	o := &Orchestrator{kinds: connectors.NewRegistry(labelKind{name: "cf", label: "Cloud Flare"})}
	m := strings.Replace(string(example.Manifest), "label: Example DNS", "label: cloud   FLARE", 1)
	file := filepath.Join(t.TempDir(), "manifest.yml")
	if err := os.WriteFile(file, []byte(m), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := o.registerDevConnector(DevConnector{Manifest: file, URL: "http://127.0.0.1:1"}); err == nil {
		t.Fatal("a built in label was accepted")
	}
}
