package v1

import (
	"time"

	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
)

type (
	NameIn struct {
		Name string `json:"name"`
	}
	RoleIn struct {
		Role string `json:"role"`
	}
	InviteIn struct {
		Email string `json:"email"`
		Role  string `json:"role"`
	}
	CredentialIn struct {
		Name     string `json:"name"`
		URL      string `json:"url"`
		Username string `json:"username"`
		Password string `json:"password"` // "" keeps the stored one on update
	}
	KeyOut struct {
		Token string         `json:"token"` // shown once
		Key   service.APIKey `json:"key"`
	}
	PasswordIn struct {
		Current string `json:"current"`
		Next    string `json:"next"`
	}
)

func (in CredentialIn) spec() service.CredentialSpec {
	return service.CredentialSpec{
		Name:     in.Name,
		URL:      in.URL,
		Username: in.Username,
		Password: in.Password,
	}
}

func orgID(c *echo.Context) string { return scope(c).Org.ID }

// ---- orgs ----

func (h *H) Orgs() Endpoint {
	return Get(func(c *echo.Context) ([]service.Org, error) { return paged[service.Org](c)(h.Orch.Orgs(rc(c), who(c))) }).Paged()
}

func (h *H) CreateOrg() Endpoint {
	return JSON(201, func(c *echo.Context, in NameIn) (service.Org, error) {
		if in.Name != "" {
			return h.Orch.CreateNamedOrg(rc(c), who(c), in.Name)
		}
		return h.Orch.CreateOrg(rc(c), who(c))
	})
}

func (h *H) GetOrg() Endpoint {
	return Get(func(c *echo.Context) (service.Org, error) { return *scope(c).Org, nil })
}

func (h *H) SetOrgSettings() Endpoint {
	return JSON(200, func(c *echo.Context, in Blob) (service.Org, error) {
		return h.Orch.SetOrgSettings(rc(c), orgID(c), string(in))
	}).Describe("A settings rung: a JSON object of knob names to values, checked by the service (GET /settings lists the knobs).")
}

// OrgPatch is the fields of an org that PATCH changes; a field left out stays.
type OrgPatch struct {
	Name *string `json:"name,omitempty"`
}

func (h *H) UpdateOrg() Endpoint {
	return JSON(200, func(c *echo.Context, in OrgPatch) (service.Org, error) {
		og := *scope(c).Org
		if in.Name == nil {
			return og, nil
		}
		og, _, err := h.Orch.RenameOrg(rc(c), orgID(c), *in.Name) // the panel shows stack file warnings
		return og, err
	})
}

func (h *H) FinishOrg() Endpoint {
	return JSON(200, func(c *echo.Context, _ None) (service.Org, error) { return h.Orch.FinishOrg(rc(c), orgID(c)) })
}

func (h *H) DeleteOrg() Endpoint {
	return Done(func(c *echo.Context, _ None) error { return h.Orch.DeleteOrg(rc(c), orgID(c)) })
}

// ---- members and invites ----

func (h *H) Members() Endpoint {
	return Get(func(c *echo.Context) ([]service.Member, error) {
		return paged[service.Member](c)(h.Orch.Members(rc(c), orgID(c)))
	}).Paged()
}

func (h *H) SetRole() Endpoint {
	return Done(func(c *echo.Context, in RoleIn) error {
		return h.Orch.SetRole(rc(c), orgID(c), c.Param("user"), in.Role)
	})
}

func (h *H) RemoveMember() Endpoint {
	return Done(func(c *echo.Context, _ None) error { return h.Orch.RemoveMember(rc(c), orgID(c), c.Param("user")) })
}

// Invites is the org's pending invites; ?all=true adds used and expired ones.
func (h *H) Invites() Endpoint {
	return Get(func(c *echo.Context) ([]service.Invite, error) {
		if c.QueryParam("all") == "true" {
			return paged[service.Invite](c)(h.Orch.Invites(rc(c), orgID(c)))
		}
		return paged[service.Invite](c)(h.Orch.PendingInvites(rc(c), orgID(c)))
	}).Q("all").Paged()
}

func (h *H) Invite() Endpoint {
	return JSON(201, func(c *echo.Context, in InviteIn) (service.Invite, error) {
		return h.Orch.Invite(rc(c), orgID(c), in.Email, in.Role, who(c))
	})
}

func (h *H) RevokeInvite() Endpoint {
	return Done(func(c *echo.Context, _ None) error { return h.Orch.RevokeInvite(rc(c), orgID(c), c.Param("invite")) })
}

func (h *H) LookupInvite() Endpoint {
	return Get(func(c *echo.Context) (service.Invite, error) { return h.Orch.LookupInvite(rc(c), c.Param("token")) })
}

func (h *H) AcceptInvite() Endpoint {
	return Done(func(c *echo.Context, _ None) error { return h.Orch.AcceptInvite(rc(c), c.Param("token"), who(c)) })
}

// ---- registry credentials and git connectors ----

func (h *H) Credentials() Endpoint {
	return Get(func(c *echo.Context) ([]service.Credential, error) { return list(h.Orch.Credentials(rc(c), orgID(c))) })
}

func (h *H) CreateCredential() Endpoint {
	return JSON(201, func(c *echo.Context, in CredentialIn) (service.Credential, error) {
		return h.Orch.CreateCredential(rc(c), orgID(c), in.spec())
	})
}

func (h *H) UpdateCredential() Endpoint {
	return JSON(200, func(c *echo.Context, in CredentialIn) (service.Credential, error) {
		return h.Orch.UpdateCredential(rc(c), orgID(c), c.Param("credential"), in.spec())
	})
}

func (h *H) DeleteCredential() Endpoint {
	return Done(func(c *echo.Context, _ None) error {
		return h.Orch.DeleteCredential(rc(c), orgID(c), c.Param("credential"))
	})
}

func (h *H) Connectors() Endpoint {
	return Get(func(c *echo.Context) ([]service.Connector, error) { return list(h.Orch.Connectors(rc(c), orgID(c))) })
}

// ConnectorPatch is the fields of a connector that PATCH changes.
type ConnectorPatch struct {
	Name string `json:"name"`
}

func (h *H) UpdateConnector() Endpoint {
	return JSON(200, func(c *echo.Context, in ConnectorPatch) (service.Connector, error) {
		return h.Orch.RenameConnector(rc(c), orgID(c), c.Param("connector"), in.Name)
	})
}

func (h *H) DeleteConnector() Endpoint {
	return Done(func(c *echo.Context, _ None) error {
		return h.Orch.DeleteConnector(rc(c), orgID(c), c.Param("connector"))
	})
}

// ---- the caller ----

func (h *H) Me() Endpoint {
	return Get(func(c *echo.Context) (service.User, error) { return middleware.Principal(c).User, nil })
}

func (h *H) ChangePassword() Endpoint {
	return Done(func(c *echo.Context, in PasswordIn) error {
		return h.Orch.ChangePassword(rc(c), who(c), "", in.Current, in.Next, service.RequestMeta{IP: c.RealIP(), UserAgent: c.Request().UserAgent()})
	})
}

func (h *H) Keys() Endpoint {
	return Get(func(c *echo.Context) ([]service.APIKey, error) { return list(h.Orch.Keys(rc(c), who(c))) })
}

// KeyIn is a key to mint: Level is the optional ceiling (viewer, member,
// owner), Stack the optional stack slug.
type KeyIn struct {
	Name      string     `json:"name"`
	Level     string     `json:"level,omitempty" enum:"viewer,member,owner,admin"`
	Stack     string     `json:"stack,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"` // the key stops working then; none = never
}

// MintKey binds the key to the route's org with the caller's live role (B36).
func (h *H) MintKey() Endpoint {
	return JSON(201, func(c *echo.Context, in KeyIn) (KeyOut, error) {
		tok, k, err := h.Orch.MintKeyUntil(rc(c), middleware.Principal(c), orgID(c), in.Name, in.Level, in.Stack, in.ExpiresAt)
		return KeyOut{tok, k}, err
	})
}

// CodeIn is a CLI login exchange.
type CodeIn struct {
	Code string `json:"code"`
}

// CLICode answers the browser that approved a CLI login with the one-time
// code it hands to the CLI's loopback listener; the key is the account's.
func (h *H) CLICode() Endpoint {
	return JSON(201, func(c *echo.Context, in NameIn) (CodeIn, error) {
		code, err := h.Orch.CLICode(rc(c), middleware.Principal(c), in.Name)
		return CodeIn{code}, err
	})
}

// ExchangeCLICode swaps a code for the key, once.
func (h *H) ExchangeCLICode() Endpoint {
	return JSON(201, func(c *echo.Context, in CodeIn) (KeyOut, error) {
		tok, k, err := h.Orch.ExchangeCLICode(rc(c), in.Code)
		return KeyOut{tok, k}, err
	})
}

// MintUnboundKey is the admin's key for no org in particular.
func (h *H) MintUnboundKey() Endpoint {
	return JSON(201, func(c *echo.Context, in NameIn) (KeyOut, error) {
		tok, k, err := h.Orch.MintKey(rc(c), middleware.Principal(c), "", in.Name, "", "")
		return KeyOut{tok, k}, err
	})
}

func (h *H) RevokeKey() Endpoint {
	return Done(func(c *echo.Context, _ None) error {
		return h.Orch.RevokeKey(rc(c), middleware.Principal(c), c.Param("key"))
	})
}

func (h *H) Settings() Endpoint {
	return Get(func(c *echo.Context) ([]service.Knob, error) { return list(h.Orch.Settings(), nil) })
}
