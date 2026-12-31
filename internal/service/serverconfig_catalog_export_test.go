package service

import "net/http"

// WithCatalogClient swaps the connector list reader's HTTP client for the
// external tests: the guarded one refuses the loopback addresses they use.
func WithCatalogClient(c *http.Client) Option {
	return withSetup(func(o *Orchestrator) { o.cat.client = c })
}
