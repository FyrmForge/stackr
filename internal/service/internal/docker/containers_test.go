package docker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/docker/docker/client"
)

// The hardening of a spec reaches the create call: no-new-privileges, sysctls, a read
// only root and the tmpfs mounts. A spec without them sends none.
func TestCreateSendsTheHardening(t *testing.T) {
	var sent []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/create") {
			var b map[string]any
			_ = json.NewDecoder(r.Body).Decode(&b)
			sent = append(sent, b)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"Id":"abc"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	c, err := client.NewClientWithOpts(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatal(err)
	}
	cli := &Client{cli: c}
	ctx := context.Background()
	if _, err := cli.Create(ctx, ContainerSpec{Name: "a", Image: "busybox", NoNewPrivileges: true, ReadOnlyRoot: true, Tmpfs: map[string]string{"/tmp": "size=64m,mode=1777"}, Sysctls: map[string]string{"net.ipv4.tcp_retries2": "8"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.Create(ctx, ContainerSpec{Name: "b", Image: "busybox"}); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 2 {
		t.Fatalf("create calls: %d", len(sent))
	}
	host := func(i int) map[string]any { h, _ := sent[i]["HostConfig"].(map[string]any); return h }
	if so, _ := host(0)["SecurityOpt"].([]any); len(so) != 1 || so[0] != "no-new-privileges" {
		t.Errorf("security opt: %v", host(0)["SecurityOpt"])
	}
	if host(0)["ReadonlyRootfs"] != true {
		t.Errorf("read only root: %v", host(0)["ReadonlyRootfs"])
	}
	if tm, _ := host(0)["Tmpfs"].(map[string]any); tm["/tmp"] != "size=64m,mode=1777" {
		t.Errorf("tmpfs: %v", host(0)["Tmpfs"])
	}
	if sc, _ := host(0)["Sysctls"].(map[string]any); sc["net.ipv4.tcp_retries2"] != "8" {
		t.Errorf("sysctls: %v", host(0)["Sysctls"])
	}
	if host(1)["Sysctls"] != nil {
		t.Errorf("a plain spec got sysctls: %v", host(1)["Sysctls"])
	}
	if host(1)["SecurityOpt"] != nil || host(1)["ReadonlyRootfs"] == true || host(1)["Tmpfs"] != nil {
		t.Errorf("a plain spec was hardened: %v", host(1))
	}
}
