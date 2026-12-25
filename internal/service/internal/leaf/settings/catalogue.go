// Package settings is the one catalogue of knobs every surface enumerates,
// the cascade (server → org → stack → env → tile) and the install-wide rows
// of the settings table. A knob's Key is the only spelling of its name.
package settings

import "slices"

type Type string

const (
	TInt   Type = "int"
	TFloat Type = "float"
	TBool  Type = "bool"
	TStr   Type = "string"
)

// Scope is which rungs may set a knob. Flat knobs have no rungs: one row in
// the settings table, install-wide.
type Scope uint8

const (
	Server Scope = 1 << iota
	Org
	Stack
	Env
	Tile
	Flat

	Below = Org | Stack | Env
	All   = Server | Below
)

// String names a single scope for refusals.
func (s Scope) String() string {
	switch s {
	case Server:
		return "server"
	case Org:
		return "org"
	case Stack:
		return "stack"
	case Env:
		return "environment"
	case Tile:
		return "tile"
	case Flat:
		return "install"
	}
	return "scope"
}

type Knob struct {
	Key string `json:"key"`
	// Label is the knob's name on a form; refusals say it instead of Key.
	Label     string `json:"label"`
	Type      Type   `json:"type"`
	Default   string `json:"default"`
	Scopes    Scope  `json:"scopes"`
	AllowZero bool   `json:"allow_zero"` // an explicit 0 is a real value, not "clear"
	// EmptyOff: an empty write is stored as empty, which means off, instead of
	// removing the row (which would bring the default back).
	EmptyOff bool `json:"empty_off"`
	ReadOnly bool `json:"read_only"` // the installer sets it; Set refuses
	// ConfigOnly marks the server file's own binding (server_config_*): the
	// Config tab and bind verb own them, so the Settings tab and the server
	// file's settings: block skip them.
	ConfigOnly bool   `json:"config_only"`
	Desc       string `json:"desc"`
}

// DefaultsKey is the settings-table row holding the server rung of the
// cascade, a Settings blob like the org/stack/env columns.
const DefaultsKey = "defaults"

// Catalogue is enumerated, never indexed by a literal at a call site.
// ponytail: the "later" knobs (cron, metrics, multi-node) are left out until
// their feature lands; add each here with its Settings field.
var Catalogue = []Knob{
	// The cascade.
	{
		Key:       "cpu_limit",
		Label:     "CPU limit (cores)",
		Type:      TFloat,
		Default:   "0",
		Scopes:    All | Tile,
		AllowZero: true,
		Desc:      "CPU cores; 0 is unlimited; a lower level stays within a higher one",
	},
	{
		Key:       "mem_limit_mb",
		Label:     "Memory limit (MB)",
		Type:      TInt,
		Default:   "0",
		Scopes:    All | Tile,
		AllowZero: true,
		Desc:      "memory cap in MB; 0 is unlimited; a lower level stays within a higher one",
	},
	{
		Key:     "protect",
		Label:   "Password protect URLs",
		Type:    TBool,
		Default: "false",
		Scopes:  All,
		Desc:    "basic auth in front of every URL below this level",
	},
	{
		Key:    "protect_user",
		Label:  "Protect user",
		Type:   TStr,
		Scopes: All,
		Desc:   "basic auth user",
	},
	{
		Key:    "protect_password",
		Label:  "Protect password",
		Type:   TStr,
		Scopes: All,
		Desc:   "plain text or a ${{ }} ref",
	},
	{
		Key:     "internet",
		Label:   "Internet access",
		Type:    TStr,
		Default: "open",
		Scopes:  All | Tile,
		Desc:    "open, or none to cut containers off from the internet",
	},

	// Install-wide rows.
	{
		Key:     "node_shell",
		Label:   "Node shell",
		Type:    TBool,
		Default: "false",
		Scopes:  Flat,
		Desc:    "Admins can open a root shell on a node; a stolen admin login can too.",
	},
	{
		Key:     "workers",
		Label:   "Job workers",
		Type:    TInt,
		Default: "16",
		Scopes:  Flat,
		Desc:    "jobs that run at once",
	},
	{
		Key:       "image_check_interval",
		Label:     "Image check interval (minutes)",
		Type:      TInt,
		Default:   "60",
		Scopes:    Flat,
		AllowZero: true,
		Desc:      "minutes between checks for newer images; 0 is off",
	},
	{
		Key:     "seed_max_gb",
		Label:   "Largest seed dump (GB)",
		Type:    TInt,
		Default: "10",
		Scopes:  Flat,
		Desc:    "the biggest dump a new database may start from",
	},
	{
		Key:     "orphan_retention_days",
		Label:   "Orphan retention (days)",
		Type:    TInt,
		Default: "30",
		Scopes:  Flat,
		Desc:    "days an orphaned volume is kept before its last backup and delete",
	},
	{
		Key:       "pids_limit",
		Label:     "Process limit per container",
		Type:      TInt,
		Default:   "4096",
		Scopes:    Flat,
		AllowZero: true,
		Desc:      "processes and threads one container may hold, so a fork bomb stays in it; 0 is unlimited",
	},
	{
		Key:    "panel_domain",
		Label:  "Panel domain",
		Type:   TStr,
		Scopes: Flat,
		Desc:   "the domain the panel answers on",
	},
	{
		Key:     "panel_address",
		Label:   "Panel address",
		Type:    TStr,
		Default: "auto",
		Scopes:  Flat,
		Desc:    "what the panel's DNS record points at: auto, an IP address, or self when you handle that record",
	},
	{
		Key:     "update_check",
		Label:   "Check for stackr updates",
		Type:    TStr,
		Default: "6h",
		Scopes:  Flat,
		Desc:    "how often the panel looks for a new stackr release: off, 1h, 6h, daily or weekly",
	},
	{
		Key:    "root_domain",
		Label:  "Root domain",
		Type:   TStr,
		Scopes: Flat,
		Desc:   "the root domain; tiles get names under it",
	},
	{
		Key:    "acme_email",
		Label:  "ACME email",
		Type:   TStr,
		Scopes: Flat,
		Desc:   "contact address for certificates",
	},
	{
		Key:     "ipv6",
		Label:   "IPv6",
		Type:    TBool,
		Default: "false",
		Scopes:  Flat,
		Desc:    "serve and publish AAAA records over IPv6",
	},
	{
		Key:     "address_lookup",
		Label:   "Address lookup",
		Type:    TBool,
		Default: "true",
		Scopes:  Flat,
		Desc:    "ask outside services for a server's address",
	},
	{
		Key:    "trusted_proxies",
		Label:  "Trusted proxies",
		Type:   TStr,
		Scopes: Flat,
		// empty = trust none; a deleted row would bring the installer's list back
		EmptyOff: true,
		Desc:     "CIDRs whose X-Forwarded-For is trusted",
	},
	{
		Key:     "sites_through",
		Label:   "All sites reached through",
		Type:    TStr,
		Default: "direct",
		Scopes:  Flat,
		Desc:    "direct or proxy: whether sites answer only connections from the trusted proxies",
	},
	{
		Key:     "panel_tailscale",
		Label:   "Panel access",
		Type:    TBool,
		Default: "false",
		Scopes:  Flat,
		Desc:    PanelTailscaleHint,
	},
	{
		Key:    "proxy_custom",
		Label:  "Custom Caddy config",
		Type:   TStr,
		Scopes: Flat,
		Desc:   "admin-only extra Caddy config",
	},
	{
		Key:     "cleanup_enabled",
		Label:   "Nightly cleanup",
		Type:    TBool,
		Default: "true",
		Scopes:  Flat,
		Desc:    "nightly image and build cache sweep",
	},
	{
		Key:     "cleanup_schedule",
		Label:   "Cleanup schedule",
		Type:    TStr,
		Default: "30 4 * * *",
		Scopes:  Flat,
		Desc:    "five-field cron. Empty is 4:30 daily.",
	},
	{
		Key:      "registry_cleanup_schedule",
		Label:    "Registry cleanup schedule",
		Type:     TStr,
		Default:  "15 4 * * *",
		Scopes:   Flat,
		EmptyOff: true,
		Desc:     "five-field cron. Empty is off.",
	},
	{
		Key:     "registry_keep",
		Label:   "Registry versions kept",
		Type:    TInt,
		Default: "3",
		Scopes:  Flat,
		Desc:    "newest versions kept per repository. A version an env runs is always kept.",
	},
	{
		Key:     "orphans_enabled",
		Label:   "Orphan sweep",
		Type:    TBool,
		Default: "true",
		Scopes:  Flat,
		Desc:    "back up and delete orphaned volumes past retention",
	},
	{
		Key:     "orphans_schedule",
		Label:   "Orphan sweep schedule",
		Type:    TStr,
		Default: "@daily",
		Scopes:  Flat,
		Desc:    "five-field cron. Empty is 0:00 daily.",
	},
	{
		Key:     "panel_backup_enabled",
		Label:   "Panel backups",
		Type:    TBool,
		Default: "true",
		Scopes:  Flat,
		Desc:    "the panel archives itself on its schedule",
	},
	{
		Key:     "panel_backup_schedule",
		Label:   "Panel backup schedule",
		Type:    TStr,
		Default: "0 3 * * *",
		Scopes:  Flat,
		Desc:    "five-field cron. Empty is 3:00 daily.",
	},
	{
		Key:     "panel_backup_keep",
		Label:   "Panel backups kept",
		Type:    TInt,
		Default: "14",
		Scopes:  Flat,
		Desc:    "scheduled panel archives kept at the destination",
	},
	{
		Key:    "panel_backup_dest",
		Label:  "Panel backup destination id",
		Type:   TStr,
		Scopes: Flat,
		Desc:   "global backup destination id for panel archives; empty is local",
	},

	{
		Key:     "observe_enabled",
		Label:   "Keep metrics history",
		Type:    TBool,
		Default: "false",
		Scopes:  Flat,
		Desc:    "keep metrics history in the stackr-observe container",
	},
	{
		Key:     "observe_metrics_retention",
		Label:   "Metrics retention (days)",
		Type:    TInt,
		Default: "30",
		Scopes:  Flat,
		Desc:    "days of metrics history kept",
	},
	{
		Key:     "observe_min_free",
		Label:   "Free disk floor (GB)",
		Type:    TInt,
		Default: "5",
		Scopes:  Flat,
		Desc:    "GB of free disk below which metrics stop being written",
	},
	{
		Key:     "observe_logs_enabled",
		Label:   "Keep logs",
		Type:    TBool,
		Default: "true",
		Scopes:  Flat,
		Desc:    "keep logs in the stackr-observe container, with metrics history on",
	},
	{
		Key:     "observe_logs_retention",
		Label:   "Logs retention (days)",
		Type:    TInt,
		Default: "7",
		Scopes:  Flat,
		Desc:    "days of logs kept",
	},
	{
		Key:     "observe_logs_max_size",
		Label:   "Logs size cap (GB)",
		Type:    TInt,
		Default: "10",
		Scopes:  Flat,
		Desc:    "GB of disk the logs may use; the oldest days go first",
	},
	{
		Key:     "observe_max_memory",
		Label:   "Memory cap (MB)",
		Type:    TInt,
		Default: "1024",
		Scopes:  Flat,
		Desc:    "MB of memory the stackr-observe container may use, at least 256",
	},
	{
		Key:     "observe_access_query",
		Label:   "Access log query string",
		Type:    TBool,
		Default: "false",
		Scopes:  Flat,
		Desc:    "keep the query string in access logs",
	},
	{
		Key:     "observe_access_ip",
		Label:   "Access log client IP",
		Type:    TBool,
		Default: "true",
		Scopes:  Flat,
		Desc:    "keep the client address in access logs",
	},
	{
		Key:     "observe_access_headers",
		Label:   "Access log headers",
		Type:    TBool,
		Default: "false",
		Scopes:  Flat,
		Desc:    "keep all request headers in access logs, cookies and Authorization included; off keeps User-Agent only",
	},

	{
		Key:    "alert_webhook_url",
		Label:  "Alert webhook URL",
		Type:   TStr,
		Scopes: Flat,
		Desc:   "where alerts are posted as JSON; empty is off (the Alerts tab)",
	},
	{
		Key:    "heartbeat_url",
		Label:  "Heartbeat URL",
		Type:   TStr,
		Scopes: Flat,
		Desc:   "a dead-man's-switch URL the panel GETs every minute; empty is off (the Alerts tab)",
	},

	// The server file's binding (stackr-server.yml); written by
	// BindServerConfig, shown on the admin Config tab.
	{
		Key:        "server_config_connector",
		Label:      "Server file connector",
		Type:       TStr,
		Scopes:     Flat,
		ConfigOnly: true,
		Desc:       "id of the server connector the server file is read through",
	},
	{
		Key:        "server_config_repo",
		Label:      "Server file repo",
		Type:       TStr,
		Scopes:     Flat,
		ConfigOnly: true,
		Desc:       "the repo that holds stackr-server.yml; empty is unbound",
	},
	{
		Key:        "server_config_branch",
		Label:      "Server file branch",
		Type:       TStr,
		Scopes:     Flat,
		ConfigOnly: true,
		Desc:       "the branch of the server file; empty is the repo's default",
	},
	{
		Key:        "server_config_path",
		Label:      "Server file path",
		Type:       TStr,
		Scopes:     Flat,
		ConfigOnly: true,
		Desc:       "path of the server file in the repo; empty is stackr-server.yml",
	},
	{
		Key:        "server_config_auto",
		Label:      "Server file auto apply",
		Type:       TBool,
		Default:    "false",
		Scopes:     Flat,
		ConfigOnly: true,
		Desc:       "apply a server plan with no impact lines and no removals by itself",
	},
}

// Default is a knob's catalogue default, "" for an unknown key.
func Default(key string) string {
	k, _ := lookup(key)
	return k.Default
}

// cronKnobs hold a five-field cron line (CRON_TZ= allowed). An empty write
// removes the row, so the default time applies; the on/off switches are
// separate knobs.
var cronKnobs = map[string]bool{
	"panel_backup_schedule":     true,
	"cleanup_schedule":          true,
	"orphans_schedule":          true,
	"registry_cleanup_schedule": true,
}

// IsCron says whether key holds a cron line.
func IsCron(key string) bool { return cronKnobs[key] }

// retired are keys that once were settings. A server file or API call that
// still names one is accepted and ignored, so prod configs do not break.
var retired = map[string]bool{
	"backup_run_concurrency":     true,
	"backup_restore_concurrency": true,
}

// Retired reports a key that was removed from the catalogue.
func Retired(key string) bool { return retired[key] }

func lookup(key string) (Knob, bool) {
	i := slices.IndexFunc(Catalogue, func(k Knob) bool { return k.Key == key })
	if i < 0 {
		return Knob{}, false
	}
	return Catalogue[i], true
}

// PanelTailscaleHint is the line at the panel over Tailscale switch, in the
// connector dialog and the settings row.
const PanelTailscaleHint = "Tailnet only closes public access. If the connector is unavailable, panel access requires recovery over SSH."
