package extmanifest

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// The Tailscale connector's own manifest passes the checks, and its setup
// step says what to show while it joins.
func TestTailscaleManifestParses(t *testing.T) {
	b, err := os.ReadFile("../../../../cmd/stackr-tailscale/manifest.yml")
	if err != nil {
		t.Fatal(err)
	}
	m, err := ParseWithLifecycle(b, func(string) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	if m.Setup[0].BusyNote != "Joining your tailnet. This can take a minute." {
		t.Errorf("busy note = %q", m.Setup[0].BusyNote)
	}
	var steps string
	for _, g := range m.Setup[0].Guides {
		steps += strings.Join(g.Steps, "\n")
	}
	for _, w := range []string{"turn off key expiry", "reachable from the internet", "MagicDNS", "no autogroup:admin"} {
		if !strings.Contains(steps, w) {
			t.Errorf("guides do not say %q", w)
		}
	}
	tag, ts := m.Setup[0].Guides[0], m.Setup[0].Guides[1]
	if len(tag.Steps) != 1 || !strings.Contains(tag.Steps[0], "tagOwners") || len(tag.Code) != 1 {
		t.Errorf("tag snippet is not under the tagOwners step: %v %v", tag.Steps, tag.Code)
	}
	if !strings.Contains(ts.Steps[2], "**Keys** (click to open) **> Auth Keys**") || len(ts.Code) != 0 {
		t.Errorf("tailscale guide order is wrong:\n%s", strings.Join(ts.Steps, "\n"))
	}
	if !strings.Contains(ts.Steps[3], "**Devices > Core**") || !strings.Contains(ts.Steps[3], "optional") || !strings.Contains(ts.Steps[4], "**Generate**") {
		t.Errorf("optional Devices > Core step is not after Auth Keys:\n%s", strings.Join(ts.Steps, "\n"))
	}
	if strings.Contains(strings.Join(ts.Steps, ""), "{device_name|") {
		t.Error("key expiry step still follows the name box")
	}
	rule := m.Setup[0].Guides[2]
	code := strings.Join(rule.Code, "\n")
	if !rule.Closed || len(rule.Steps) != 1 || !strings.Contains(code, `"ip": ["tcp:80", "tcp:443", "udp:53", "tcp:53"]`) || strings.Contains(code, "accept") {
		t.Errorf("access rule guide is wrong: closed=%v steps=%d code=%s", rule.Closed, len(rule.Steps), code)
	}
	if strings.Contains(steps, "Status tab") || strings.Contains(steps, "first block") || strings.Contains(steps, "second block") {
		t.Errorf("old wording is back:\n%s", steps)
	}
}

func TestBusyNoteIsChecked(t *testing.T) {
	b, err := os.ReadFile("../../../../cmd/stackr-tailscale/manifest.yml")
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Replace(string(b), "busy_note: Joining your tailnet. This can take a minute.", "busy_note: "+strings.Repeat("x", 121), 1)
	if _, err := ParseWithLifecycle([]byte(long), func(string) bool { return false }); err == nil {
		t.Error("a 121 character busy note passed")
	}
}

// A credential pasted into any other text box is refused as a secret, so the form never echoes it back.
func TestTailscaleTextBoxesRefuseAKey(t *testing.T) {
	b, err := os.ReadFile("../../../../cmd/stackr-tailscale/manifest.yml")
	if err != nil {
		t.Fatal(err)
	}
	m, err := ParseWithLifecycle(b, func(string) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range m.Setup[0].Fields {
		if f.Type != TypeText {
			continue
		}
		if f.NotPattern == "" {
			t.Errorf("%s does not refuse a key", f.Name)
			continue
		}
		re := regexp.MustCompile(f.NotPattern)
		for _, key := range []string{"tskey-client-abc123", "tskey-auth-abc123", "hskey-auth-abc123-def456", strings.Repeat("0a1b2c", 8)} {
			if !re.MatchString(key) {
				t.Errorf("%s: not_pattern misses the key %s", f.Name, key)
			}
		}
	}
}
