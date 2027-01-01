//go:build integration

package docker

import (
	"context"
	"errors"
	"testing"
	"time"
)

// runningAlpine starts a container that sleeps, for actions to run in.
func runningAlpine(t *testing.T, d *Client, ctx context.Context) string {
	t.Helper()
	name := uniq("stkr-it-act")
	id, err := d.Run(ctx, ContainerSpec{
		Name:   name,
		Image:  testImage,
		Cmd:    []string{"sleep", "300"},
		Labels: map[string]string{"stkr.test": name},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.StopRemove(context.WithValue(context.Background(), forceRemovalKey{}, true), id) })
	return id
}

func TestExecActionAgainstDaemon(t *testing.T) {
	d, ctx := newClient(t)
	id := runningAlpine(t, d, ctx)

	// env reaches the command, stdin reaches it and ends, exit 20 is a result.
	res, err := d.ExecAction(ctx, id, ActionSpec{
		Cmd:      []string{"sh", "-c", `read line; echo "env=$PW stdin=$line"; echo refused >&2; exit 20`},
		Env:      []string{"PW=s3cret"},
		Stdin:    "from-stdin\n",
		HasStdin: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Code != 20 || res.Stdout != "env=s3cret stdin=from-stdin\n" || res.Stderr != "refused\n" {
		t.Fatalf("got %+v", res)
	}
	running, err := d.ExecRunning(ctx, res.ExecID)
	if err != nil || running {
		t.Fatalf("finished exec: running=%v err=%v", running, err)
	}

	// a deadline mid-command is outcome unknown, and the command still runs
	short, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	res, err = d.ExecAction(short, id, ActionSpec{Cmd: []string{"sleep", "30"}})
	if !errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("want outcome unknown, got %v", err)
	}
	if res.ExecID == "" {
		t.Fatal("no exec id to ask about")
	}
	running, err = d.ExecRunning(ctx, res.ExecID)
	if err != nil || !running {
		t.Fatalf("timed out exec should still run: running=%v err=%v", running, err)
	}
}
