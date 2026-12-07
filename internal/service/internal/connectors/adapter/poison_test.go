package adapter_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/FyrmForge/stackr/internal/service/errs"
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

// A malformed answer's error keeps a fixed sentence and a short part of the
// decoder's text, never the 1 MB field name it quotes.
func TestMalformedAnswerErrorIsShort(t *testing.T) {
	body := `{"` + strings.Repeat("A", 1<<20) + `":1}`
	k := adapter.NewKind("7", full, canned(200, body))
	c := k.New()
	if err := json.Unmarshal([]byte(`{"name":"n","settings":{}}`), c); err != nil {
		t.Fatal(err)
	}
	d, _ := connectors.DNSOf(c)
	_, err := d.Zones(context.Background())
	if err == nil || len(err.Error()) > 400 {
		t.Fatalf("error text: %v bytes", len(fmt.Sprint(err)))
	}
}

// A format character (a bidi override) in a field name is not plain text.
func TestFieldNameWithFormatCharacterIsRefused(t *testing.T) {
	body := `{"error":{"kind":"invalid","message":"x","fields":[{"field":"to` + "\u202e" + `ken","message":"Bad."}]}}`
	c := adapter.NewKind("7", full, canned(400, body)).New()
	err := c.Setup(map[string]string{"token": "x"})
	var inv errs.Invalid
	if err == nil || errors.As(err, &inv) {
		t.Fatalf("err = %v", err)
	}
}

// A record a connector reports with an empty name is the apex, "@", as the
// records sync names it.
func TestEmptyRecordNameIsTheApex(t *testing.T) {
	body := `{"records":[{"name":"","type":"A","ttl":300,"data":"203.0.113.5"}]}`
	c := adapter.NewKind("7", full, canned(200, body)).New()
	if err := json.Unmarshal([]byte(`{"name":"n","settings":{}}`), c); err != nil {
		t.Fatal(err)
	}
	d, _ := connectors.DNSOf(c)
	rs, err := d.Get(context.Background(), "example.com")
	if err != nil || len(rs) != 1 || rs[0].RR().Name != "@" {
		t.Fatalf("records %v, err %v", rs, err)
	}
}
