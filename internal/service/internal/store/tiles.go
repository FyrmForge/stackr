package store

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"time"
)

// Tile is a row of tiles. JSON-shaped columns stay strings: the tile leaf
// parses them.
type Tile struct {
	ID                     string          `db:"id" json:"id"`
	StackID                string          `db:"stack_id" json:"stack_id"`
	EnvironmentID          string          `db:"environment_id" json:"environment_id"`
	Name                   string          `db:"name" json:"name"`
	Slug                   string          `db:"slug" json:"slug"`
	Kind                   string          `db:"kind" json:"kind"`
	GitURL                 string          `db:"git_url" json:"git_url"`
	GitBranch              string          `db:"git_branch" json:"git_branch"`
	ImageRef               string          `db:"image_ref" json:"image_ref"`
	DockerfilePath         string          `db:"dockerfile_path" json:"dockerfile_path"`
	BuildContext           string          `db:"build_context" json:"build_context"`
	WatchPaths             string          `db:"watch_paths" json:"watch_paths"`
	EnvJSON                string          `db:"env_json" json:"env_json"`
	BuildArgs              string          `db:"build_args" json:"build_args"`
	Volumes                string          `db:"volumes" json:"volumes"`
	Command                string          `db:"command" json:"command"`
	Entrypoint             string          `db:"entrypoint" json:"entrypoint"`
	ContainerPort          int             `db:"container_port" json:"container_port"`
	PublishedPorts         string          `db:"published_ports" json:"published_ports"`
	EndpointProtocol       string          `db:"endpoint_protocol" json:"endpoint_protocol"`
	HealthHTTPPath         string          `db:"health_http_path" json:"health_http_path"`
	HealthHTTPStatus       int             `db:"health_http_status" json:"health_http_status"`
	HealthHTTPIntervalS    int             `db:"health_http_interval_s" json:"health_http_interval_s"`
	HealthHTTPTimeoutS     int             `db:"health_http_timeout_s" json:"health_http_timeout_s"`
	HealthHTTPRetries      int             `db:"health_http_retries" json:"health_http_retries"`
	HealthExecCmd          string          `db:"health_exec_cmd" json:"health_exec_cmd"`
	HealthExecIntervalS    int             `db:"health_exec_interval_s" json:"health_exec_interval_s"`
	HealthExecTimeoutS     int             `db:"health_exec_timeout_s" json:"health_exec_timeout_s"`
	HealthExecRetries      int             `db:"health_exec_retries" json:"health_exec_retries"`
	HealthExecStartPeriodS int             `db:"health_exec_start_period_s" json:"health_exec_start_period_s"`
	CPULimit               float64         `db:"cpu_limit" json:"cpu_limit"`
	MemLimitMB             int             `db:"mem_limit_mb" json:"mem_limit_mb"`
	User                   string          `db:"user" json:"user"`
	ShmSizeMB              int             `db:"shm_size_mb" json:"shm_size_mb"`
	Privileged             bool            `db:"privileged" json:"privileged"`
	Devices                string          `db:"devices" json:"devices"`
	Lan                    string          `db:"lan" json:"lan"` // lines: ip|cidr[:port] or all
	HostNetwork            bool            `db:"host_network" json:"host_network"`
	RestartPolicy          string          `db:"restart_policy" json:"restart_policy"`
	DependsOn              string          `db:"depends_on" json:"depends_on"`
	Files                  string          `db:"files" json:"files"`
	SharedNet              string          `db:"shared_net" json:"shared_net"`
	Replicas               int             `db:"replicas" json:"replicas"`
	UpdatePolicy           string          `db:"update_policy" json:"update_policy"`
	TagPolicy              string          `db:"tag_policy" json:"tag_policy"`
	Schedule               string          `db:"schedule" json:"schedule"`               // cron: the cron expression
	Trigger                string          `db:"trigger" json:"trigger"`                 // function: manual | on_deploy
	Paused                 bool            `db:"paused" json:"paused"`                   // cron: the schedule is off
	TimeoutMinutes         int             `db:"timeout_minutes" json:"timeout_minutes"` // cron, function: a run's timeout
	ProvisionFrom          *string         `db:"provision_from" json:"provision_from"`   // slice: <stack>:<env>:<tile> as written
	DefaultAccess          *string         `db:"default_access" json:"default_access"`   // slice: read | write
	OnRemove               *string         `db:"on_remove" json:"on_remove"`             // slice: keep | drop
	SliceAccess            SliceAccessList `db:"slice_access" json:"slice_access"`       // consumers: access per slice tile
	VersionDays            *int            `db:"version_days" json:"version_days"`       // bucket slice: days old versions are kept; nil = default, 0 = versioning off
	QuotaGB                *int            `db:"quota_gb" json:"quota_gb"`               // bucket slice: hard size cap; nil or 0 = none
	CORSOrigins            OriginList      `db:"cors_origins" json:"cors_origins"`       // bucket slice: origins CORS allows
	SliceURL               *string         `db:"slice_url" json:"url"`                   // postgres slice: what url, host and port point at, direct | pooled; nil = direct
	Extensions             NameList        `db:"extensions" json:"extensions"`           // postgres slice: the extensions its database lists
	CreatedAt              time.Time       `db:"created_at" json:"created_at"`
	UpdatedAt              time.Time       `db:"updated_at" json:"updated_at"`
	ExpiresAt              *time.Time      `db:"expires_at" json:"expires_at"`           // a branch slice: swept after this; nil = never
	BranchOf               *string         `db:"branch_of" json:"branch_of"`             // a branch slice: the slice tile id it was copied from
	PublishedAllow         string          `db:"published_allow" json:"published_allow"` // who may reach the published ports, one entry per line; "" = anyone
	Internet               string          `db:"internet" json:"internet"`               // "" inherit | open | none
	BuildInternet          string          `db:"build_internet" json:"build_internet"`   // "" open | none: the image build has no network
}

// SliceAccess is one consumer's access to a slice tile of its env.
type SliceAccess struct {
	From   string `json:"from"`   // the slice tile's slug
	Access string `json:"access"` // read | write
}

// SliceAccessList is a JSON array column; no entries reads back as nil.
type SliceAccessList []SliceAccess

func (l SliceAccessList) Value() (driver.Value, error) {
	if l == nil {
		return "[]", nil
	}
	b, err := json.Marshal([]SliceAccess(l))
	return string(b), err
}

func (l *SliceAccessList) Scan(src any) error {
	if err := scanJSON("SliceAccessList", src, (*[]SliceAccess)(l)); err != nil {
		return err
	}
	if len(*l) == 0 {
		*l = nil
	}
	return nil
}

// OriginList is a JSON array column of strings; no entries reads back as nil.
type OriginList []string

func (l OriginList) Value() (driver.Value, error) { return StringList(l).Value() }

func (l *OriginList) Scan(src any) error {
	if err := (*StringList)(l).Scan(src); err != nil {
		return err
	}
	if len(*l) == 0 {
		*l = nil
	}
	return nil
}

type TileStore interface {
	Create(ctx context.Context, t Tile) error
	Get(ctx context.Context, id string) (Tile, error)
	GetBySlug(ctx context.Context, envID, slug string) (Tile, error)
	ListByEnv(ctx context.Context, envID string) ([]Tile, error)
	ListByStack(ctx context.Context, stackID string) ([]Tile, error)
	ListByKind(ctx context.Context, kind string) ([]Tile, error)
	ListAll(ctx context.Context) ([]Tile, error)
	Update(ctx context.Context, t Tile) error
	// SetImageRef writes image_ref and no other column.
	SetImageRef(ctx context.Context, id, ref string) error
	Delete(ctx context.Context, id string) error
}

var tilesT = newTable[Tile]("tiles", nil)

type tiles struct{ crud[Tile] }

func (s tiles) GetBySlug(ctx context.Context, envID, slug string) (Tile, error) {
	return s.one(ctx, "environment_id = ? AND slug = ?", envID, slug)
}

func (s tiles) SetImageRef(ctx context.Context, id, ref string) error {
	res, err := s.q.ExecContext(ctx, "UPDATE tiles SET image_ref = ? WHERE id = ?", ref, id)
	return affected(res, err)
}

func (s tiles) ListAll(ctx context.Context) ([]Tile, error) { return s.many(ctx, "1 = 1") }

func (s tiles) ListByEnv(ctx context.Context, envID string) ([]Tile, error) {
	return s.many(ctx, "environment_id = ?", envID)
}

func (s tiles) ListByStack(ctx context.Context, stackID string) ([]Tile, error) {
	return s.many(ctx, "stack_id = ?", stackID)
}

func (s tiles) ListByKind(ctx context.Context, kind string) ([]Tile, error) {
	return s.many(ctx, "kind = ?", kind)
}

// Image is a row of images: a built image and the watch cache, by ref.
type Image struct {
	ID         string     `db:"id" json:"id"`
	Ref        string     `db:"ref" json:"ref"`
	Digest     string     `db:"digest" json:"digest"`
	BuiltAt    *time.Time `db:"built_at" json:"built_at"`
	LastDigest string     `db:"last_digest" json:"last_digest"`
	LastTag    string     `db:"last_tag" json:"last_tag"`
	LastError  string     `db:"last_error" json:"last_error"`
	// LastVersion is the version label of LastDigest ("" = none or not read).
	LastVersion string `db:"last_version" json:"last_version"`
	// VersionErr is set when the last label read failed ("" = fine).
	VersionErr string     `db:"version_err" json:"version_err"`
	CheckedAt  *time.Time `db:"checked_at" json:"checked_at"`
	CreatedAt  time.Time  `db:"created_at" json:"created_at"`
}

// Newer says image watch saw a digest other than the one running.
func (i Image) Newer() bool { return i.LastDigest != "" && i.Digest != "" && i.LastDigest != i.Digest }

type ImageStore interface {
	Create(ctx context.Context, i Image) error
	Get(ctx context.Context, id string) (Image, error)
	GetByRef(ctx context.Context, ref string) (Image, error)
	List(ctx context.Context) ([]Image, error)
	Update(ctx context.Context, i Image) error
	Delete(ctx context.Context, id string) error
}

var imagesT = newTable[Image]("images", nil)

type images struct{ crud[Image] }

func (s images) GetByRef(ctx context.Context, ref string) (Image, error) {
	return s.one(ctx, "ref = ?", ref)
}

func (s images) List(ctx context.Context) ([]Image, error) { return s.many(ctx, "1 = 1") }

// Domain is a row of domains.
type Domain struct {
	ID            string    `db:"id" json:"id"`
	TileID        string    `db:"tile_id" json:"tile_id"`
	Host          string    `db:"host" json:"host"`
	Path          string    `db:"path" json:"path"`
	ContainerPort int       `db:"container_port" json:"container_port"`
	HTTPS         bool      `db:"https" json:"https"`
	ForceHTTPS    bool      `db:"force_https" json:"force_https"`
	RedirectTo    string    `db:"redirect_to" json:"redirect_to"`
	Auto          bool      `db:"auto" json:"auto"`
	ResourceID    *string   `db:"resource_id" json:"resource_id"` // the resource that named an auto or apex host
	Position      int       `db:"position" json:"position"`
	ProxyJSON     string    `db:"proxy_json" json:"proxy_json"`
	RawCaddy      string    `db:"raw_caddy" json:"raw_caddy"`
	CreatedAt     time.Time `db:"created_at" json:"created_at"`
	// Records is the custom DNS records declared on the host.
	Records CustomRecords `db:"records" json:"records"`
	// TileIngress is the ingress this address names; "" = its domain's default.
	TileIngress string `db:"tile_ingress" json:"tile_ingress"`
}

type DomainStore interface {
	Create(ctx context.Context, d Domain) error
	Get(ctx context.Context, id string) (Domain, error)
	ListByTile(ctx context.Context, tileID string) ([]Domain, error)
	List(ctx context.Context) ([]Domain, error)
	Update(ctx context.Context, d Domain) error
	Delete(ctx context.Context, id string) error
}

var domainsT = newTable[Domain]("domains", nil)

type domains struct{ crud[Domain] }

func (s domains) ListByTile(ctx context.Context, tileID string) ([]Domain, error) {
	return s.many(ctx, "tile_id = ?", tileID)
}

func (s domains) List(ctx context.Context) ([]Domain, error) { return s.many(ctx, "1 = 1") }
