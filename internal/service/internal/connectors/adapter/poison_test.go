package adapter_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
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

// A connection that does not answer the ranges question never holds up
// another connection of the same kind.
func TestTrustedOfTwoConnectionsRunsTogether(t *testing.T) {
	release := make(chan struct{})
	call := func(ctx context.Context, _, path string, body []byte) (int, []byte, error) {
		if path != adapter.PathTrusted {
			return 200, []byte(`{}`), nil
		}
		if strings.Contains(string(body), `"slow"`) {
			select {
			case <-release:
			case <-ctx.Done():
			}
			return 0, nil, ctx.Err()
		}
		return 200, []byte(`{"ranges":["198.51.100.0/24"]}`), nil
	}
	k := adapter.NewKind("7", full, call)
	open := func(s string) connectors.Conn {
		c := k.New()
		if err := json.Unmarshal([]byte(`{"name":"n","settings":{"id":"`+s+`"}}`), c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	slow, _ := connectors.TileIngressOf(open("slow"))
	fast, _ := connectors.TileIngressOf(open("fast"))
	done := make(chan struct{})
	go func() { _, _ = slow.Trusted(context.Background(), "proxy"); close(done) }()
	time.Sleep(50 * time.Millisecond)
	got := make(chan error, 1)
	go func() { _, err := fast.Trusted(context.Background(), "proxy"); got <- err }()
	select {
	case err := <-got:
		if err != nil {
			t.Errorf("fast: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("the other connection waited for the one that does not answer")
	}
	close(release)
	<-done
}
