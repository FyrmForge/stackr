package render

import "github.com/FyrmForge/stackr/internal/service"

// ProxyNote is the badge text of a node whose proxy config is not current:
// "Proxy applying" or "Proxy behind since 14:05". ok is false when the node
// has no proxy lane or is current.
func ProxyNote(p *service.NodeProxy) (label string, ok bool) {
	switch {
	case p == nil, p.State == service.ProxyOK:
		return "", false
	case p.State == service.ProxyBehind:
		return "Proxy behind since " + p.Since.Format("15:04"), true
	}
	return "Proxy applying", true
}
