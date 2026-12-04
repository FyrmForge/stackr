package adapter_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/connectors/adapter"
)

// A setup answer is only taken when the stored form of the connection loads
// again.
func TestSetupKeepsOnlyWhatLoadsAgain(t *testing.T) {
	settings := `{"k":"` + strings.Repeat("a", adapter.MaxSettings-8) + `"}`
	name := strings.Repeat("<", 500)
	ans, _ := json.Marshal(map[string]any{"settings": json.RawMessage(settings), "name": name})
	k := adapter.NewKind("7", full, canned(200, string(ans)))
	c := k.New()
	if err := c.Setup(map[string]string{"token": "x"}); err != nil {
		return // refused is fine
	}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, k.New()); err != nil {
		t.Fatalf("setup took a connection that cannot be opened again: %v", err)
	}
}
