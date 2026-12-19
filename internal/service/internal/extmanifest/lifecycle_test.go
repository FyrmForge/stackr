package extmanifest

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

const lifecycleManifest = `
lifecycle:
  install:
    permissions: [storage]
    steps:
      - id: prepare
        name: Prepare local state
        command: [connector, init]
        retry_safe: true
        timeout_seconds: 30
  active:
    command: [connector, serve, "two words", "", "${LITERAL}"]
    permissions: [storage, public_internet, private_listener]
  upgrade:
    permissions: [storage]
    steps:
      - id: migrate
        name: Migrate local state
        command: [connector, migrate]
  remove:
    permissions: [storage, public_internet, account_settings]
    warnings: [This device will be removed.]
    steps:
      - id: clear_dns
        name: Clear DNS entries
        description: Remove DNS entries owned by the device.
        command: [connector, cleanup, dns]
      - id: retire_device
        name: Retire the device
        warnings: [Clients will lose their connection.]
        command: [connector, cleanup, device]
        retry_safe: false
`

func lifecycleFixture(t *testing.T) string {
	t.Helper()
	base := strings.Replace(fixture(t), "contract: 1", "contract: 2", 1)
	return strings.Replace(base, "network:\n  - out: api.example.com\n    reason: To call the provider API.\n", "", 1) + lifecycleManifest
}

func TestLifecycleContractNegotiation(t *testing.T) {
	legacy := fixture(t)
	for _, parseLegacy := range []func([]byte, func(string) bool) (*Manifest, error){Parse, ParseWithLifecycle} {
		m, err := parseLegacy([]byte(legacy), builtin)
		if err != nil || m.Contract != Contract || m.Lifecycle != nil || m.Raw != legacy {
			t.Fatalf("legacy parse = %v, %v", m, err)
		}
	}
	check := func(parse func([]byte, func(string) bool) (*Manifest, error), src, key string) {
		t.Helper()
		m, err := parse([]byte(src), builtin)
		var r *Refusal
		if m != nil || !errors.As(err, &r) || r.Key != key {
			t.Fatalf("parse = %v, %v, want refusal for %s", m, err, key)
		}
	}
	check(Parse, lifecycleFixture(t), "contract")
	check(ParseWithLifecycle, legacy+lifecycleManifest, "lifecycle")
	check(ParseWithLifecycle, legacy+"\nlifecycle: null\n", "lifecycle")
	check(ParseWithLifecycle, strings.Replace(legacy, "contract: 1", "contract: 2", 1), "lifecycle")
	check(ParseWithLifecycle, strings.Replace(lifecycleFixture(t), "contract: 2", "contract: 3", 1), "contract")
}

func TestLifecycleManifest(t *testing.T) {
	src := lifecycleFixture(t)
	m, err := ParseWithLifecycle([]byte(src), builtin)
	if err != nil {
		t.Fatal(err)
	}
	l := m.Lifecycle
	if m.Contract != LifecycleContract || m.Raw != src || !slices.Equal(l.Active.Command, []string{"connector", "serve", "two words", "", "${LITERAL}"}) {
		t.Fatalf("active command = %q", l.Active.Command)
	}
	if step := l.Install.Steps[0]; step.ID != "prepare" || !step.RetrySafe || step.TimeoutSeconds != 30 {
		t.Errorf("install step = %+v", step)
	}
	if l.Upgrade.Reversible != nil || l.Upgrade.Steps[0].RetrySafe || l.Upgrade.Steps[0].TimeoutSeconds != DefaultLifecycleTimeoutSeconds {
		t.Errorf("upgrade = %+v", l.Upgrade)
	}
	if len(l.Remove.Steps) != 2 || l.Remove.Steps[0].ID != "clear_dns" ||
		l.Remove.Steps[1].ID != "retire_device" || l.Remove.Steps[1].RetrySafe ||
		l.Remove.Steps[0].Description == "" || len(l.Remove.Warnings) != 1 || len(l.Remove.Steps[1].Warnings) != 1 {
		t.Errorf("remove = %+v", l.Remove)
	}
	// An ID is scoped to its stage. An external upgrade may explicitly say
	// that it cannot be reversed, which the review must relay.
	src = strings.Replace(src, "id: migrate", "id: prepare", 1)
	src = strings.Replace(src, "  upgrade:\n    permissions: [storage]", "  upgrade:\n    permissions: [public_internet]\n    reversible: false", 1)
	m, err = ParseWithLifecycle([]byte(src), builtin)
	if err != nil {
		t.Fatal(err)
	}
	if reversible := m.Lifecycle.Upgrade.Reversible; reversible == nil || *reversible {
		t.Errorf("external upgrade reversibility = %v", reversible)
	}
}

func TestLifecycleManifestRefusals(t *testing.T) {
	base := lifecycleFixture(t)
	for _, tt := range []struct{ name, from, to, want string }{
		{"unknown stage", "  install:", "  before_install:", "before_install"},
		{"unknown step key", "retry_safe: true", "permissions: [storage]", "permissions"},
		{"duplicate stage key", "  install:", "  install: {}\n  install:", "line"},
		{"missing active", "  active:\n    command: [connector, serve, \"two words\", \"\", \"${LITERAL}\"]\n    permissions: [storage, public_internet, private_listener]\n", "", "lifecycle.active.command"},
		{"duplicate step ID", "id: retire_device", "id: clear_dns", "lifecycle.remove.steps[1].id"},
		{"invalid step ID", "id: prepare", "id: Prepare", "lifecycle.install.steps[0].id"},
		{"missing name", "name: Prepare local state", "name: '  '", "lifecycle.install.steps[0].name"},
		{"empty command", "command: [connector, init]", "command: []", "lifecycle.install.steps[0].command"},
		{"scalar command", "command: [connector, init]", "command: connector", "command"},
		{"non-string argument", "command: [connector, init]", "command: [connector, 42]", "command"},
		{"null argument", "command: [connector, init]", "command: [connector, null]", "command"},
		{"null byte", "command: [connector, init]", `command: [connector, "\0"]`, "lifecycle.install.steps[0].command[1]"},
		{"unknown permission", "permissions: [storage]", "permissions: [nodes.read]", "lifecycle.install.permissions[0]"},
		{"null permission", "permissions: [storage]", "permissions: [storage, null]", "permissions"},
		{"duplicate permission", "permissions: [storage]", "permissions: [storage, storage]", "lifecycle.install.permissions[1]"},
		{"listener in finite stage", "permissions: [storage]", "permissions: [private_listener]", "lifecycle.install.permissions[0]"},
		{"account credentials during install", "permissions: [storage]", "permissions: [account_settings]", "lifecycle.install.permissions[0]"},
		{"account credentials during active", "[storage, public_internet, private_listener]", "[account_settings]", "lifecycle.active.permissions[0]"},
		{"old host-scoped egress", "public_internet", "egress", "new public_internet request and approval"},
		{"host list is incompatible with public permission", "lifecycle:\n", "network:\n  - out: api.example.com\n    reason: Reach a provider.\nlifecycle:\n", "network:"},
		{"public upgrade without reversibility", "  upgrade:\n    permissions: [storage]", "  upgrade:\n    permissions: [public_internet]", "lifecycle.upgrade.reversible"},
		{"ambiguous retry", "retry_safe: true", "retry_safe: on", "line"},
		{"quoted retry", "retry_safe: true", `retry_safe: "true"`, "line"},
		{"fractional timeout", "timeout_seconds: 30", "timeout_seconds: 1.5", "timeout_seconds"},
		{"zero timeout", "timeout_seconds: 30", "timeout_seconds: 0", "timeout_seconds"},
		{"long timeout", "timeout_seconds: 30", "timeout_seconds: 601", "timeout_seconds"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			src := strings.Replace(base, tt.from, tt.to, 1)
			if src == base {
				t.Fatal("fixture lacks value to replace")
			}
			m, err := ParseWithLifecycle([]byte(src), builtin)
			if m != nil || err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("parse = %v, %v, want %q", m, err, tt.want)
			}
		})
	}
}
