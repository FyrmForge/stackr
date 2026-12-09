package service

import (
	"strings"
	"testing"
)

func TestTileKindFor(t *testing.T) {
	for _, c := range []struct{ what, from, runs, want string }{
		{"app", "image", "service", "image"},
		{"app", "repo", "service", "service"},
		{"app", "repo", "cron", "cron"},
		{"app", "image", "function", "function"},
		{"database", "repo", "cron", "operated"},
		{"slice", "", "", "slice"},
	} {
		if got := TileKindFor(c.what, c.from, c.runs); got != c.want {
			t.Errorf("%v = %q", c, got)
		}
	}
}

func TestTileBasicsApply(t *testing.T) {
	var tl Tile
	if err := (TileBasics{Port: 80, Volumes: " data:/d ", Env: "A=1\n# c\nB=x=y"}).Apply(&tl); err != nil {
		t.Fatal(err)
	}
	if tl.ContainerPort != 80 || tl.Volumes != "data:/d" || tl.EnvJSON != `{"A":"1","B":"x=y"}` {
		t.Errorf("tile = %+v", tl)
	}
	if err := (TileBasics{Env: "A=1\nnope\nalso"}).Apply(&tl); err == nil || !strings.Contains(err.Error(), "2, 3") {
		t.Errorf("bad lines = %v", err)
	}
}
