package render

import (
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service"
)

func TestProxyNote(t *testing.T) {
	since := time.Date(2026, 12, 10, 14, 5, 0, 0, time.UTC)
	for _, c := range []struct {
		p    *service.NodeProxy
		want string
	}{
		{nil, ""},
		{&service.NodeProxy{State: service.ProxyOK}, ""},
		{&service.NodeProxy{State: service.ProxyApplying, Since: since}, "Proxy applying"},
		{&service.NodeProxy{State: service.ProxyBehind, Since: since}, "Proxy behind since 14:05"},
	} {
		got, ok := ProxyNote(c.p)
		if got != c.want || ok != (c.want != "") {
			t.Errorf("ProxyNote(%+v) = %q, %v", c.p, got, ok)
		}
	}
}
