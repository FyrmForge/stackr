package panelmaint

import (
	"context"
	"net"
	"net/http"
	"time"
)

// Healthy polls one time. Older public releases lack a maintenance socket
// and still answer on their directly bound HTTP address.
func Healthy(ctx context.Context, dataDir, address string) bool {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	if dataDir != "" {
		local := Client(SocketPath(dataDir), 0)
		defer local.CloseIdleConnections()
		healthy, err := getHealth(ctx, local, Origin)
		if !unavailable(err) {
			return healthy
		}
	}
	direct := &http.Client{
		Transport:     &http.Transport{},
		CheckRedirect: stopRedirect,
	}
	defer direct.CloseIdleConnections()
	healthy, _ := getHealth(ctx, direct, "http://"+address)
	return healthy
}

func getHealth(ctx context.Context, client *http.Client, origin string) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+healthPath, nil)
	if err != nil {
		return false, err
	}
	res, err := client.Do(req)
	if err != nil {
		return false, err
	}
	_ = res.Body.Close()
	return res.StatusCode == http.StatusOK, nil
}

func DirectAddress(host, port string) string {
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	return net.JoinHostPort(host, port)
}
