package domain_test

import (
	"encoding/json"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
)

func TestBuildSetsHTTPGracePeriod(t *testing.T) {
	out, err := domain.Build(install, one(row("app.example.com", domain.Extras{})), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Apps struct {
			HTTP struct {
				Grace string         `json:"grace_period"`
				Delay any            `json:"shutdown_delay"`
				Srv   map[string]any `json:"servers"`
			} `json:"http"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(out, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Apps.HTTP.Grace != "5s" || cfg.Apps.HTTP.Delay != nil {
		t.Fatalf("apps.http grace_period=%q shutdown_delay=%v", cfg.Apps.HTTP.Grace, cfg.Apps.HTTP.Delay)
	}
	for name, s := range cfg.Apps.HTTP.Srv {
		if _, ok := s.(map[string]any)["grace_period"]; ok {
			t.Fatalf("server %s carries grace_period", name)
		}
	}
}
