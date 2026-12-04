package service

import (
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors/adapter"
	"github.com/FyrmForge/stackr/internal/service/internal/extmanifest"
)

// DevConnector is developer mode: a manifest file, the URL the developer's
// connector listens on, and the token that connector calls stackr with. It
// is filled from dev.env alone (cmd/stackrd/devenv.go); production has no
// such file. Manifest and URL together switch it on.
type DevConnector struct {
	Manifest, URL string
	// Token is only kept: the connector API that would check it is not
	// mounted yet. It is never logged.
	Token string
}

// devKindID names the developer's kind: x-dev.
const devKindID = "dev"

// registerDevConnector registers the developer's connector as a server
// level kind, talking to it directly with no container. A bad manifest
// stops the start, with the refusal's words.
func (o *Orchestrator) registerDevConnector(d DevConnector) error {
	if d.Manifest == "" || d.URL == "" {
		return nil
	}
	b, err := os.ReadFile(d.Manifest)
	if err != nil {
		return fmt.Errorf("developer connector: manifest unreadable: %w", err)
	}
	names := make([]string, 0)
	for _, e := range o.kinds.Entries() {
		names = append(names, e.Kind.Name())
	}
	m, err := extmanifest.Parse(b, func(n string) bool { return slices.Contains(names, n) })
	if err != nil {
		return fmt.Errorf("developer connector: %w", err)
	}
	call := adapter.HTTPCaller(&http.Client{Timeout: adapter.WriteTimeout + time.Second}, strings.TrimRight(d.URL, "/"))
	return o.AddConnectorKind(adapter.NewKind(devKindID, m, call), ConnectorOwner{Scope: connectors.ServerScope})
}
