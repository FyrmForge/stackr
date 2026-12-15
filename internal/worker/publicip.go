package worker

import (
	"encoding/json"
	"net/http"

	"github.com/FyrmForge/stackr/internal/pubip"
)

// PublicIPRoute is POST /v1/public-ip: the outside lookup run from this
// node. It takes no input, so it cannot be made to fetch anything else.
const PublicIPRoute = "/v1/public-ip"

// PublicIP is its answer; "" means the providers disagree or did not answer.
type PublicIP struct {
	IP string `json:"ip"`
}

func (s *Server) publicIP(w http.ResponseWriter, r *http.Request) {
	look := s.cfg.PublicIP
	if look == nil {
		look = pubip.Lookup
	}
	var out PublicIP
	if ip, err := look(r.Context()); err == nil && ip.IsValid() {
		out.IP = ip.String()
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}
