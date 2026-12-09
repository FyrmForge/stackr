package deploy

import (
	"slices"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/params"
)

// the outputs list names what Endpoint.Outputs can publish
func TestRefOutputsMatchEndpoint(t *testing.T) {
	e := params.Endpoint{Port: 80, Protocol: "http", Alias: "a", Domains: []params.Domain{{Host: "x.dev"}}}
	for k := range e.Outputs() {
		if !slices.Contains(outputs, k) {
			t.Errorf("output %q is not offered", k)
		}
	}
}
