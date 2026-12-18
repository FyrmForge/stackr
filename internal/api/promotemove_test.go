package api_test

import (
	"context"
	"strings"
	"testing"
)

// A rollback or promote that names moves goes down the Move and promote path:
// a list the plan does not have is refused with a conflict and queues nothing,
// and a member who may not place envs is refused.
func TestPromoteMoveBodyRoutes(t *testing.T) {
	w := newWorld(t)
	rel := w.env.Release(t, w.tile.Stack, 3)
	const env = "/orgs/acme/stacks/shop/envs/dev"
	before, _ := w.env.Orch.Jobs(context.Background(), 50)
	for _, verb := range []string{"rollback", "promote"} {
		code, body := w.do(t, w.owner, "POST", env+"/"+verb+"/"+rel, `{"move":["shop/prod@000000000000"]}`)
		if code != 409 || !strings.Contains(body, "What moves has changed") {
			t.Errorf("owner %s with a move the plan lacks = %d %s", verb, code, body)
		}
	}
	m := w.env.User(t, "dev@x", false)
	w.env.Member(t, w.acme, m, "member")
	key := w.env.APIKey(t, m, w.acme)
	for _, verb := range []string{"rollback", "promote"} {
		if code, body := w.do(t, key, "POST", env+"/"+verb+"/"+rel, `{"move":["shop/prod"]}`); code != 403 {
			t.Errorf("member %s with moves = %d %s", verb, code, body)
		}
	}
	after, _ := w.env.Orch.Jobs(context.Background(), 50)
	if len(after) != len(before) {
		t.Errorf("refused calls queued %d jobs", len(after)-len(before))
	}
}
