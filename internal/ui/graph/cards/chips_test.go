package cards

import "testing"

func TestChipsWaitingStaysAlone(t *testing.T) {
	shown, more := Chips("service", true, Access{Waiting: true}, false, "")
	if len(shown) != 1 || shown[0].Text != "Waiting for an admin" || more != 2 {
		t.Fatalf("got %v +%d", shown, more)
	}
	if shown, more = Chips("service", true, Access{}, false, ""); len(shown) != 2 || more != 0 {
		t.Fatalf("got %v +%d", shown, more)
	}
}

func TestChipsViaChipFollowsKind(t *testing.T) {
	shown, _ := Chips("service", false, Access{}, false, "Cloudflare")
	if len(shown) != 2 || shown[0].Text != "service" || shown[1].Text != "Cloudflare" {
		t.Fatalf("got %v", shown)
	}
}

// An installed outside connector's card carries the connector chip and words
// for its states.
func TestInstallCardWords(t *testing.T) {
	if KindLabel("xinstall") != "connector" {
		t.Error("no connector chip")
	}
	for st, want := range map[string]string{
		"starting": "Starting", "stopped": "Stopped", "warning": "Has a warning", "running": "Online",
		"installing": "Installing", "updating": "Updating", "removing": "Removing",
	} {
		if _, got := word(st, ""); got != want {
			t.Errorf("word(%q) = %q, want %q", st, got, want)
		}
	}
}
