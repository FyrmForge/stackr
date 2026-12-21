package v1

import (
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/service"
)

// JobLogOut is a job and its log from an offset: poll again from Next
// until End.
type JobLogOut struct {
	Job  service.Job `json:"job"`
	Log  string      `json:"log"`
	Next int64       `json:"next"`
	End  bool        `json:"end"`
}

// PollState lets job events report a pause even before the log grows.
func (out JobLogOut) PollState() string { return out.Job.Waits }

func (h *H) GetJob() Endpoint {
	return Get(func(c *echo.Context) (service.Job, error) { return h.Orch.GetJob(rc(c), c.Param("job")) })
}

// PollJob is the job plus its log from ?offset=.
func (h *H) PollJob() Endpoint {
	return Get(func(c *echo.Context) (JobLogOut, error) {
		var offset int64
		if err := echo.QueryParamsBinder(c).Int64("offset", &offset).BindError(); err != nil {
			return JobLogOut{}, err
		}
		j, l, err := h.Orch.PollJob(rc(c), c.Param("job"), offset)
		return JobLogOut{j, string(l.Chunk), l.Next, l.End}, err
	}).Q("offset")
}

func (h *H) CancelJob() Endpoint {
	return Done(func(c *echo.Context, _ None) error { return h.Orch.CancelJob(rc(c), c.Param("job")) })
}

// Jobs is every job, newest first; ?state= repeated to filter, ?limit= caps.
func (h *H) Jobs() Endpoint {
	return Get(func(c *echo.Context) ([]service.Job, error) {
		var limit int
		if err := echo.QueryParamsBinder(c).Int("limit", &limit).BindError(); err != nil {
			return nil, err
		}
		return list(h.Orch.Jobs(rc(c), limit, c.QueryParams()["state"]...))
	}).Q("state", "limit")
}

// ScopeJobs is the org's jobs, or one stack's or env's (the route's level);
// ?state= repeated filters, ?limit= caps.
func (h *H) ScopeJobs(atStack, atEnv bool) Endpoint {
	return Get(func(c *echo.Context) ([]service.Job, error) {
		limit := 20
		if err := echo.QueryParamsBinder(c).Int("limit", &limit).BindError(); err != nil {
			return nil, err
		}
		var stack, env string
		if atStack {
			stack = stackID(c)
		}
		if atEnv {
			env = envID(c)
		}
		return list(h.Orch.ScopeJobs(rc(c), orgID(c), stack, env, limit, c.QueryParams()["state"]...))
	}).Q("state", "limit")
}
