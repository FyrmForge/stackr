package v1

import (
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
)

// OperatorReviewIn is the file to review: its text with where it came from
// (paste, upload or cli), or a link to it.
type OperatorReviewIn struct {
	YAML   string `json:"yaml"`
	Source string `json:"source"`
	Link   string `json:"link"`
}

// OperatorImportIn is an import or an update: the reviewed text with the hash,
// digest, source and current_revision the review gave back. An update is
// refused unless current_revision is the revision that runs now.
type OperatorImportIn struct {
	YAML    string `json:"yaml"`
	Hash    string `json:"hash"`
	Digest  string `json:"digest"`
	Source  string `json:"source"`
	Update  bool   `json:"update"`
	Current int    `json:"current_revision,omitempty"`
}

// OperatorShareIn is who may use an operator: every org, or the listed ones.
type OperatorShareIn struct {
	OrgIDs []string `json:"org_ids"`
	All    bool     `json:"all"`
}

func (h *H) ListOperators() Endpoint {
	return Get(func(c *echo.Context) ([]service.OperatorView, error) {
		return list(h.Orch.Operators(rc(c)))
	})
}

// ShowOperator reads an operator; ?revision=N adds that revision's file.
func (h *H) ShowOperator() Endpoint {
	return Get(func(c *echo.Context) (service.OperatorDetail, error) {
		var rev int
		if err := echo.QueryParamsBinder(c).Int("revision", &rev).BindError(); err != nil || rev < 0 {
			return service.OperatorDetail{}, errs.Invalidf("revision", "revision is a revision number, 0 or more")
		}
		return h.Orch.Operator(rc(c), c.Param("name"), rev)
	}).Q("revision")
}

func (h *H) ReviewOperator() Endpoint {
	return JSON(200, func(c *echo.Context, in OperatorReviewIn) (service.OperatorReview, error) {
		return h.Orch.ReviewOperator(rc(c), service.OperatorInput{YAML: in.YAML, Source: in.Source, Link: in.Link})
	})
}

func (h *H) ImportOperator() Endpoint {
	return JSON(200, func(c *echo.Context, in OperatorImportIn) (service.OperatorView, error) {
		return h.Orch.ImportOperator(rc(c), middleware.Principal(c), service.OperatorImport{
			YAML: in.YAML, Hash: in.Hash, Digest: in.Digest, Source: in.Source, Update: in.Update, Current: in.Current,
		})
	})
}

func (h *H) ShareOperator() Endpoint {
	return JSON(200, func(c *echo.Context, in OperatorShareIn) (service.OperatorView, error) {
		return h.Orch.ShareOperator(rc(c), middleware.Principal(c), c.Param("name"), in.All, in.OrgIDs)
	})
}

func (h *H) RemoveOperator() Endpoint {
	return Done(func(c *echo.Context, _ None) error {
		return h.Orch.RemoveOperator(rc(c), middleware.Principal(c), c.Param("name"))
	})
}
