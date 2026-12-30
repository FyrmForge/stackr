package servicetest

import (
	"context"

	"github.com/FyrmForge/stackr/internal/service/internal/flow/operated"
)

// zfake is a third operated engine with no features, the proof that a basic
// engine is one registration. It registers once, before any test runs, and
// stays: a test-time write to the registry would race the jobs reading it.
// The name sorts after s3, so pinned engine lists keep their order.
type zfake struct{}

func init() { operated.Engines["zfake"] = zfake{} }

func (zfake) Definition() operated.Definition {
	return operated.Definition{
		Image:     "zfake:1",
		Port:      6000,
		Volumes:   func(int) []string { return []string{"/data"} },
		Config:    func(i operated.Instance) []string { return []string{"ZFAKE_PASSWORD=" + i.AdminPassword} },
		SliceNoun: "thing",
		SliceName: func(s string) string { return s },
		SliceSep:  "--",
	}
}

func (zfake) Ready(context.Context, operated.Instance, operated.Tools) error { return nil }

func (zfake) Provision(context.Context, operated.Instance, operated.Slice, operated.Tools) error {
	return nil
}

func (zfake) Drop(context.Context, operated.Instance, operated.Slice, operated.Tools) error {
	return nil
}

func (zfake) Bind(context.Context, operated.Instance, operated.Slice, operated.Grant, string, []operated.Grant, operated.Tools) error {
	return nil
}

func (zfake) Unbind(context.Context, operated.Instance, operated.Slice, operated.Grant, operated.Tools) error {
	return nil
}

func (zfake) Bindings(i operated.Instance, s operated.Slice) []operated.Binding {
	return []operated.Binding{
		{Name: "url", Value: "zfake://" + s.User + "@" + i.Host + "/" + s.Name, Secret: true, RequiresNetwork: true},
		{Name: "user", Value: s.User},
		{Name: "password", Value: s.Password, Secret: true},
	}
}

func (zfake) Backup(string, operated.Instance) []string { return nil }

func (zfake) Restore(string, string, operated.Instance) []string { return nil }
