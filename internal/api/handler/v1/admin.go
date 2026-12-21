package v1

import (
	"errors"

	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
)

type (
	AdminIn struct {
		Admin bool `json:"admin"`
	}
	SetPassIn struct {
		Password string `json:"password"`
	}
	ValueIn struct {
		Value string `json:"value"`
	}
	// SettingIn sets one knob; Confirm is the code a 409 carried, for a
	// root_domain change that opens private sites.
	SettingIn struct {
		Value   string `json:"value"`
		Confirm string `json:"confirm,omitempty"`
	}
	// AlertsIn sets the alert webhook: url "" keeps the stored one, a
	// missing secret keeps the stored one, "" clears it.
	AlertsIn struct {
		URL    string  `json:"url"`
		Secret *string `json:"secret,omitempty"`
	}
	TagIn struct {
		Tag string `json:"tag"`
	}
	VersionOut struct {
		Version string `json:"version"`
	}
	UpgradeOut struct {
		Latest string `json:"latest"`
		Newer  bool   `json:"newer"`
	}
)

func (h *H) AllOrgs() Endpoint {
	return Get(func(c *echo.Context) ([]service.Org, error) { return list(h.Orch.AllOrgs(rc(c))) })
}

func (h *H) Users() Endpoint {
	return Get(func(c *echo.Context) ([]service.User, error) { return list(h.Orch.Users(rc(c))) })
}

func (h *H) SetAdmin() Endpoint {
	return Done(func(c *echo.Context, in AdminIn) error { return h.Orch.SetAdmin(rc(c), c.Param("user"), in.Admin) })
}

func (h *H) EnableUser() Endpoint {
	return Done(func(c *echo.Context, _ None) error { return h.Orch.EnableUser(rc(c), c.Param("user")) })
}

func (h *H) DisableUser() Endpoint {
	return Done(func(c *echo.Context, _ None) error { return h.Orch.DisableUser(rc(c), c.Param("user")) })
}

func (h *H) SetPassword() Endpoint {
	return Done(func(c *echo.Context, in SetPassIn) error {
		return h.Orch.SetPassword(rc(c), c.Param("user"), in.Password)
	})
}

func (h *H) Images() Endpoint {
	return Get(func(c *echo.Context) ([]service.Image, error) { return list(h.Orch.Images(rc(c))) })
}

func (h *H) CheckAllImages() Endpoint {
	return Job(func(c *echo.Context, _ None) (service.Job, error) { return h.Orch.CheckImages(rc(c), "", "") })
}

func (h *H) Version() Endpoint {
	return Get(func(c *echo.Context) (VersionOut, error) { return VersionOut{h.Orch.Version()}, nil })
}

func (h *H) CheckUpgrade() Endpoint {
	return Get(func(c *echo.Context) (UpgradeOut, error) {
		latest, newer, err := h.Orch.CheckUpgrade(rc(c))
		return UpgradeOut{latest, newer}, err
	})
}

func (h *H) Upgrade() Endpoint {
	return Job(func(c *echo.Context, in TagIn) (service.Job, error) { return h.Orch.Upgrade(rc(c), in.Tag) })
}

// UpgradeWorkers (server admin) rolls every worker to the panel's build, one at a time.
func (h *H) UpgradeWorkers() Endpoint {
	return Job(func(c *echo.Context, _ None) (service.Job, error) {
		j, err := h.Orch.UpdateWorkers(rc(c), middleware.Principal(c))
		var active *service.WorkerRolloutActiveError
		if errors.As(err, &active) {
			c.Response().Header().Set("Location", "/api/v1/admin/jobs/"+active.JobID)
		}
		return j, err
	})
}

func (h *H) PanelBackups() Endpoint {
	return Get(func(c *echo.Context) ([]service.BackupRun, error) { return list(h.Orch.PanelBackups(rc(c))) })
}

// PanelBackupIn picks where a run-now panel backup goes: a server
// destination's name or id, "local", or empty for the scheduled one.
type PanelBackupIn struct {
	Dest string `json:"dest"`
}

func (PanelBackupIn) BodyOptional() {}

func (h *H) PanelBackupNow() Endpoint {
	return Job(func(c *echo.Context, in PanelBackupIn) (service.Job, error) {
		return h.Orch.PanelBackupNow(rc(c), in.Dest)
	})
}

func (h *H) SyncProxy() Endpoint {
	return Done(func(c *echo.Context, _ None) error { return h.Orch.SyncProxy(rc(c)) })
}

func (h *H) Alerts() Endpoint {
	return Get(func(c *echo.Context) (service.AlertSettings, error) { return h.Orch.AlertSettings(rc(c)) })
}

func (h *H) SetAlerts() Endpoint {
	return Done(func(c *echo.Context, in AlertsIn) error { return h.Orch.SetAlerts(rc(c), in.URL, in.Secret) })
}

func (h *H) ClearAlerts() Endpoint {
	return Done(func(c *echo.Context, _ None) error { return h.Orch.ClearAlerts(rc(c)) })
}

// TestAlert posts a test alert now; a failed delivery is a 409 that says why.
func (h *H) TestAlert() Endpoint {
	return Done(func(c *echo.Context, _ None) error { return h.Orch.TestAlert(rc(c)) })
}

func (h *H) Setting() Endpoint {
	return Get(func(c *echo.Context) (ValueIn, error) {
		v, err := h.Orch.Setting(rc(c), c.Param("setting"))
		return ValueIn{v}, err
	})
}

func (h *H) SetSetting() Endpoint {
	return h.asks(Done(func(c *echo.Context, in SettingIn) error {
		return h.Orch.SetSetting(rc(c), c.Param("setting"), in.Value, in.Confirm)
	}))
}

func (h *H) SettingDefaults() Endpoint {
	return Get(func(c *echo.Context) (service.SettingsBlob, error) { return h.Orch.SettingDefaults(rc(c)) })
}

// SetSettingDefaults merges the sent knobs into the server rung.
func (h *H) SetSettingDefaults() Endpoint {
	return Done(func(c *echo.Context, in map[string]string) error { return h.Orch.SetSettingDefaults(rc(c), in) })
}

func (h *H) GlobalBackupDests() Endpoint {
	return Get(func(c *echo.Context) ([]service.BackupDest, error) { return list(h.Orch.GlobalBackupDests(rc(c))) })
}

func (h *H) CreateGlobalBackupDest() Endpoint {
	return JSON(201, func(c *echo.Context, in DestIn) (service.BackupDest, error) {
		return h.Orch.CreateBackupDest(rc(c), nil, in.spec())
	})
}

func (h *H) UpdateGlobalBackupDest() Endpoint {
	return JSON(200, func(c *echo.Context, in DestIn) (service.BackupDest, error) {
		return h.Orch.UpdateBackupDest(rc(c), "", c.Param("dest"), in.spec())
	})
}

func (h *H) DeleteGlobalBackupDest() Endpoint {
	return Done(func(c *echo.Context, _ None) error {
		if c.QueryParam("force") == "true" { // objects untouched: bucket or credentials gone
			return h.Orch.ForceDeleteBackupDest(rc(c), c.Param("dest"))
		}
		return h.Orch.DeleteBackupDest(rc(c), "", c.Param("dest"))
	})
}
