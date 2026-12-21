package promote

import (
	"context"

	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// RolloutJournal belongs to a move's system job. Before records metadata
// that has already landed. Starting fences a possible replica change.
type RolloutJournal struct {
	Before   func(context.Context, []store.Tile) (bool, error)
	Starting func(context.Context, store.Tile) error
	Finished func(context.Context, store.Tile) error
}

type rolloutJournalKey struct{}

func WithRolloutJournal(ctx context.Context, journal RolloutJournal) context.Context {
	return context.WithValue(ctx, rolloutJournalKey{}, journal)
}

func rolloutJournalOf(ctx context.Context) RolloutJournal {
	journal, _ := ctx.Value(rolloutJournalKey{}).(RolloutJournal)
	return journal
}
