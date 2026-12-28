package tile_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// deafStart is a server that takes a start and never answers.
type deafStart struct{ *dockerfake.Fake }

func (d deafStart) Start(ctx context.Context, _ string) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Hour):
		return errors.New("still waiting after an hour")
	}
}

func TestResumeGivesUpOnAStartThatNeverAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := dockerfake.New()
		f.Containers = []docker.Container{{
			ID: "c1", State: "running",
			Labels: map[string]string{tile.LabelTile: "t1", tile.LabelRole: "replica"},
		}}
		f.StopExits = map[string]bool{"c1": true}
		l := tile.New(nil, deafStart{f}, nil)
		resume, err := l.QuiesceChecked(context.Background(), []store.Tile{{ID: "t1", Slug: "api"}})
		must(t, err)
		began := time.Now()
		err = resume()
		var ns *tile.NotStartedError
		if !errors.As(err, &ns) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("resume = %v", err)
		}
		if took := time.Since(began); took != 2*time.Minute {
			t.Errorf("gave up after %s, want 2m", took)
		}
	})
}
