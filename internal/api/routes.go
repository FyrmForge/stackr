package api

import (
	"net/http"

	"github.com/FyrmForge/stackr/internal/api/handler/v1"
	"github.com/FyrmForge/stackr/internal/authz"
)

// Gates that are not an authz verb.
const (
	Self   authz.Verb = "@self"   // any live principal: /me, the org list
	Public authz.Verb = "@public" // no principal: exchange, invites
)

// Route is one /api/v1 endpoint. Verb is the authz verb the middleware
// checks, or Self / Public; a route without one does not mount.
type Route struct {
	Method, Path, Op string
	Verb             authz.Verb
	E                v1.Endpoint
}

const (
	org   = "/orgs/:org"
	stack = org + "/stacks/:stack"
	env   = stack + "/envs/:env"
	tile  = env + "/tiles/:tile"
)

// Routes is the whole API, the table the OpenAPI dump and the CLI coverage
// test read. Verb levels live in authz; handlers never check.
func Routes(h *v1.H) []Route {
	return append(append(routes(h), scoped(h)...), placement(h)...)
}

func routes(h *v1.H) []Route {
	const (
		GET    = http.MethodGet
		POST   = http.MethodPost
		PUT    = http.MethodPut
		PATCH  = http.MethodPatch
		DELETE = http.MethodDelete
	)
	return []Route{
		// the caller
		{GET, "/me", "me.get", Self, h.Me()},
		{PUT, "/me/password", "me.password", Self, h.ChangePassword()},
		{GET, "/me/keys", "key.list", Self, h.Keys()},
		{DELETE, "/me/keys/:key", "key.revoke", Self, h.RevokeKey()},
		{POST, "/me/keys/:key/rotate", "key.rotate", Self, h.RotateKey()},
		{POST, "/me/cli-codes", "key.cli_code", Self, h.CLICode()},
		{GET, "/settings", "settings.catalogue", Self, h.Settings()},
		{POST, "/auth/exchange", "key.exchange", Public, h.ExchangeCLICode()},
		{GET, "/invites/:token", "invite.get", Public, h.LookupInvite()},
		{POST, "/join", "join.request", Public, h.RequestJoin()},
		{POST, "/join/status", "join.status", Public, h.JoinStatus()},
		{POST, "/nodes/recover", "node.recover", Public, h.RecoverNode()},
		{POST, "/nodes/renew", "node.cert_renew", Public, h.RenewNodeCert()},
		{POST, "/invites/:token/accept", "invite.accept", Self, h.AcceptInvite()},

		// orgs
		{GET, "/orgs", "org.list", Self, h.Orgs()},
		{POST, "/orgs", "org.create", "org.create", h.CreateOrg()},
		{GET, org, "org.get", "org.read", h.GetOrg()},
		{PATCH, org, "org.update", "org.write", h.UpdateOrg()},
		{PUT, org + "/settings", "org.settings", "orgdefaults.set", h.SetOrgSettings()},
		{POST, org + "/finish", "org.finish", "org.write", h.FinishOrg()},
		{DELETE, org, "org.delete", "org.write", h.DeleteOrg()},
		{GET, org + "/members", "member.list", "member.list", h.Members()},
		{PUT, org + "/members/:user", "member.role", "member.manage", h.SetRole()},
		{DELETE, org + "/members/:user", "member.remove", "member.manage", h.RemoveMember()},
		{GET, org + "/invites", "invite.list", "member.manage", h.Invites()},
		{POST, org + "/invites", "invite.create", "member.manage", h.Invite()},
		{DELETE, org + "/invites/:invite", "invite.revoke", "member.manage", h.RevokeInvite()},
		{POST, org + "/keys", "key.mint", "org.read", h.MintKey()},
		{GET, org + "/keys", "key.org-list", "member.manage", h.OrgKeys()},
		{DELETE, org + "/keys/:key", "key.org-revoke", "member.manage", h.RevokeOrgKey()},
		{GET, org + "/credentials", "credential.list", "org.read", h.Credentials()},
		{POST, org + "/credentials", "credential.create", "registry.credential.write", h.CreateCredential()},
		{PUT, org + "/credentials/:credential", "credential.update", "registry.credential.write", h.UpdateCredential()},
		{DELETE, org + "/credentials/:credential", "credential.delete", "registry.credential.write", h.DeleteCredential()},
		{GET, org + "/registry", "registry.list", "registry.image.list", h.RegistryRepos()},
		{GET, org + "/registry/versions", "registry.versions", "registry.image.list", h.RegistryVersions()},
		{DELETE, org + "/registry/versions", "registry.delete", "registry.tag.delete", h.DeleteRegistryVersion()},
		{GET, org + "/connectors", "connector.list", "org.read", h.Connectors()},
		{PATCH, org + "/connectors/:connector", "connector.update", "connector.write", h.UpdateConnector()},
		{DELETE, org + "/connectors/:connector", "connector.delete", "connector.write", h.DeleteConnector()},
		// DNS connectors: an owner's own provider account, that org only
		{GET, org + "/dns-connectors", "dns.list", "dns.manage", h.DNSConnectors(v1.OrgLevel)},
		{DELETE, org + "/dns-connectors/:connector", "dns.delete", "dns.manage", h.RemoveConnector(v1.OrgLevel)},
		{GET, org + "/dns-connectors/:connector/domains", "dns.domains", "dns.manage", h.DNSDomains(v1.OrgLevel)},
		{PUT, org + "/dns-connectors/:connector/domains/:zone", "dns.manage", "dns.manage", h.ManageDNSDomain(v1.OrgLevel)},
		{PUT, org + "/dns-connectors/:connector/domains/:zone/tile-ingress", "dns.tile-ingress", "dns.manage", h.SetDNSDomainTileIngress(v1.OrgLevel)},
		{DELETE, org + "/dns-connectors/:connector/domains/:zone", "dns.unmanage", "dns.manage", h.UnmanageDNSDomain(v1.OrgLevel)},
		{POST, org + "/dns-connectors/:connector/domains/:zone/takeover", "dns.takeover", "dns.manage", h.TakeOverDNSDomain(v1.OrgLevel)},
		{GET, org + "/dns-connectors/:connector/domains/:zone/plan", "dns.plan", "dns.manage", h.PlanDNSDomain(v1.OrgLevel)},
		{GET, org + "/dns-connectors/:connector/domains/:zone/rescope", "dns.rescope-plan", "dns.manage", h.PlanRescopeDNSDomain(v1.OrgLevel)},
		{POST, org + "/dns-connectors/:connector/domains/:zone/rescope", "dns.rescope", "dns.manage", h.RescopeDNSDomain(v1.OrgLevel)},
		{GET, org + "/dns-connectors/:connector/domains/:zone/records", "dns.records", "dns.manage", h.DNSDomainRecords(v1.OrgLevel)},
		{POST, org + "/dns-connectors/:connector/domains/:zone/records", "dns.record-add", "dns.manage", h.AddDNSDomainRecord(v1.OrgLevel)},
		{DELETE, org + "/dns-connectors/:connector/domains/:zone/records/:record", "dns.record-rm", "dns.manage", h.RemoveDNSDomainRecord(v1.OrgLevel)},
		// the Domains page: the managed domains the org may use, its own records on them
		// installed connectors: the org's (owner)
		{GET, org + "/connector-installs", "xconn.list", "connector.manage", h.ConnectorInstalls(v1.OrgLevel)},
		{POST, org + "/connector-installs/plan", "xconn.plan", "connector.manage", h.PlanConnectorInstall(v1.OrgLevel)},
		{POST, org + "/connector-installs", "xconn.install", "connector.manage", h.InstallConnector(v1.OrgLevel)},
		{GET, org + "/connector-installs/nodes", "xconn.nodes", "connector.manage", h.ConnectorNodes(v1.OrgLevel)},
		{GET, org + "/connector-installs/:install", "xconn.show", "connector.manage", h.ConnectorInstall(v1.OrgLevel)},
		{POST, org + "/connector-installs/:install/update-plan", "xconn.update-plan", "connector.manage", h.PlanConnectorUpdate(v1.OrgLevel)},
		{POST, org + "/connector-installs/:install/update", "xconn.update", "connector.manage", h.UpdateConnectorVersion(v1.OrgLevel)},
		{PUT, org + "/connector-installs/:install/limits", "xconn.limits", "connector.manage", h.SetConnectorLimits(v1.OrgLevel)},
		{PUT, org + "/connector-installs/:install/node", "xconn.move", "connector.manage", h.MoveConnector(v1.OrgLevel)},
		{DELETE, org + "/connector-installs/:install", "xconn.remove", "connector.manage", h.RemoveConnectorInstall(v1.OrgLevel)},
		{POST, org + "/connector-installs/:install/remove-plan", "xconn.remove-plan", "connector.manage", h.PlanConnectorRemoval(v1.OrgLevel)},
		{POST, org + "/connector-installs/:install/remove", "xconn.remove-start", "connector.manage", h.StartConnectorRemoval(v1.OrgLevel)},
		{POST, org + "/connector-installs/:install/lifecycle/retry", "xconn.lifecycle-retry", "connector.manage", h.RetryConnectorLifecycle(v1.OrgLevel)},
		{POST, org + "/connector-installs/:install/lifecycle/confirm-step", "xconn.lifecycle-confirm-step", "connector.manage", h.ConfirmConnectorLifecycleStep(v1.OrgLevel)},
		{POST, org + "/connector-installs/:install/lifecycle/resume", "xconn.lifecycle-resume", "connector.manage", h.ResumeConnectorLifecycle(v1.OrgLevel)},
		{POST, org + "/connector-installs/:install/lifecycle/force-remove", "xconn.lifecycle-force-remove", "connector.manage", h.ForceConnectorRemoval(v1.OrgLevel)},
		{GET, org + "/catalog", "xconn.catalog-search", "connector.manage", h.SearchCatalogs(v1.OrgLevel)},

		{GET, org + "/managed-domains", "dns.managed-list", "dns.manage", h.ManagedDomains(v1.OrgLevel)},
		{GET, org + "/managed-domains/:zone", "dns.managed-get", "dns.manage", h.ManagedDomain(v1.OrgLevel)},
		{GET, org + "/backup-dests", "dest.list", "org.read", h.BackupDests()},
		{POST, org + "/backup-dests", "dest.create", "destination.write", h.CreateBackupDest()},
		{PUT, org + "/backup-dests/:dest", "dest.update", "destination.write", h.UpdateBackupDest()},
		{DELETE, org + "/backup-dests/:dest", "dest.delete", "destination.write", h.DeleteBackupDest()},
		{GET, org + "/domain-resources", "domain-resource.list", "domain.resource", h.DomainResources()},
		{POST, org + "/domain-resources", "domain-resource.create", "domain.resource", h.CreateOrgDomainResource()},
		{PATCH, org + "/domain-resources/:resource", "domain-resource.update", "domain.resource", h.UpdateDomainResource()},
		{DELETE, org + "/domain-resources/:resource", "domain-resource.delete", "domain.resource", h.DeleteDomainResource()},
		{GET, org + "/shares", "share.list", "share.read", h.Shares()},
		{POST, org + "/shares", "share.create", "share.write", h.CreateShare()},
		{DELETE, org + "/shares/:share", "share.delete", "share.write", h.DeleteShare()},
		{POST, org + "/shares/:share/test", "share.test", "share.write", h.TestShare()},
		{GET, org + "/jobs", "job.list", "deployment.read", h.ScopeJobs(false, false)},
		{GET, stack + "/jobs", "stack.jobs", "deployment.read", h.ScopeJobs(true, false)},
		{GET, env + "/jobs", "env.jobs", "deployment.read", h.ScopeJobs(true, true)},
		{GET, org + "/jobs/:job", "job.get", "deployment.read", h.GetJob()},
		{GET, org + "/jobs/:job/log", "job.log", "deployment.read", h.PollJob()},
		{GET, org + "/jobs/:job/events", "job.events", "deployment.read", h.JobEvents()},
		{POST, org + "/jobs/:job/cancel", "job.cancel", "deployment.cancel", h.CancelJob()},

		// the org's config file; a plan by id sits under its org, where the
		// middleware checks it (v0's /org-config/plans/:id had no org)
		{PUT, org + "/config-repo", "org.config-repo", "org.config.bind", h.SetOrgConfigRepo()},
		{POST, org + "/config/plan", "org.plan", "org.config.bind", h.PlanOrgConfig()},
		{POST, org + "/config/plan-preview", "org.plan-preview", "org.config.bind", h.PreviewOrgConfig()},
		{GET, org + "/config/plans", "org.plans", "org.owner.read", h.OrgPlans()},
		{GET, org + "/config/plans/:plan", "org.plan-get", "org.owner.read", h.OrgPlan()},
		{POST, org + "/config/plans/:plan/approve", "org.plan-approve", "orgplan.approve", h.ApproveOrgPlan()},
		{POST, org + "/config/plans/:plan/reject", "org.plan-reject", "orgplan.approve", h.RejectOrgPlan()},
		{GET, org + "/config/export", "org.export", "org.config.export", h.ExportOrgConfig()},

		// volumes and backups, by id under the org
		{DELETE, org + "/volumes/:volume", "volume.delete", "tile.write", h.DeleteVolume()},
		{POST, org + "/volumes/:volume/delete", "volume.delete-backed", "tile.write", h.DeleteVolumeBacked()},
		{POST, org + "/volumes/:volume/wipe", "volume.wipe", "tile.write", h.WipeVolume()},
		{POST, org + "/volumes/:volume/restore-orphan", "volume.restore", "tile.write", h.RestoreOrphanVolume()},
		{GET, org + "/volumes/:volume/move-plan", "volume.move-plan", "tile.write", h.PlanVolumeMove()},
		{PUT, org + "/volumes/:volume/cap", "volume.cap", "tile.write", h.SetVolumeCap()},
		{POST, org + "/volumes/:volume/move-to-disk", "volume.move-to-disk", "tile.write", h.MoveVolumeToDisk()},
		{POST, org + "/volumes/:volume/discard-plain", "volume.discard-plain", "tile.write", h.DiscardPlainCopy()},
		{POST, org + "/volumes/:volume/discard-bound", "volume.discard-bound", "tile.write", h.DiscardBoundObject()},
		{GET, org + "/volumes/:volume/methods", "backup.methods", "org.read", h.BackupMethods()},
		{GET, org + "/volumes/:volume/schedules", "schedule.list", "org.read", h.BackupSchedules()},
		{POST, org + "/volumes/:volume/schedules", "schedule.create", "backup.write", h.AddBackupSchedule()},
		{PUT, org + "/schedules/:schedule", "schedule.update", "backup.write", h.UpdateBackupSchedule()},
		{DELETE, org + "/schedules/:schedule", "schedule.delete", "backup.write", h.DeleteBackupSchedule()},
		{GET, org + "/volumes/:volume/runs", "backup.list", "org.read", h.BackupRuns()},
		{POST, org + "/volumes/:volume/backups", "backup.now", "backup.write", h.BackupNow()},
		{POST, org + "/volumes/:volume/restore", "backup.restore", "backup.write", h.RestoreBackup()},

		// tiers: order is a static segment, it wins over :tier
		{GET, org + "/tiers", "tier.list", "org.read", h.Tiers()},
		{POST, org + "/tiers", "tier.create", "tier.write", h.CreateTier()},
		{PUT, org + "/tiers/order", "tier.order", "tier.write", h.ReorderTiers()},
		{PUT, org + "/tiers/pr", "tier.pr", "tier.write", h.SetPRIngress()},
		{PATCH, org + "/tiers/:tier", "tier.update", "tier.write", h.UpdateTier()},
		{DELETE, org + "/tiers/:tier", "tier.delete", "tier.write", h.DeleteTier()},

		// stacks
		{GET, org + "/stacks", "stack.list", "org.read", h.Stacks()},
		{POST, org + "/stacks", "stack.create", "stack.create", h.CreateStack()},
		{GET, stack, "stack.get", "org.read", h.GetStack()},
		{GET, stack + "/export", "stack.export", "org.read", h.ExportStack()},
		{GET, stack + "/host-grant", "hostgrant.get", "org.read", h.HostGrant()},
		{POST, stack + "/host-grant/approve", "hostgrant.approve", "hostgrant.approve", h.ApproveHostGrant()},
		{DELETE, stack + "/host-grant", "hostgrant.revoke", "hostgrant.approve", h.RevokeHostGrant()},
		{PATCH, stack, "stack.update", "stack.write", h.UpdateStack()},
		{PUT, stack + "/config-repo", "stack.config-repo", "stack.write", h.SetConfigRepo()},

		{PUT, stack + "/settings", "stack.settings", "stack.write", h.SetStackSettings()},
		{POST, stack + "/domain-resources", "domain-resource.create-stack", "domain.resource", h.CreateStackDomainResource()},
		{DELETE, stack, "stack.delete", "stack.write", h.DeleteStack()},
		{POST, stack + "/teardown", "stack.teardown", "stack.write", h.TeardownStack()},
		{POST, stack + "/image-check", "stack.image-check", "stack.write", h.CheckStackImages()},
		{GET, stack + "/releases", "release.list", "org.read", h.Releases()},
		{GET, stack + "/releases/:release", "release.get", "org.read", h.Release()},
		{GET, stack + "/envs", "env.list", "org.read", h.Envs()},
		{GET, stack + "/ladder", "env.ladder", "org.read", h.Ladder()},
		{POST, stack + "/envs", "env.create", "env.write", h.CreateEnv()},
		{PUT, stack + "/envs-order", "env.reorder", "env.write", h.ReorderEnvs()},

		// envs
		{GET, env, "env.get", "org.read", h.GetEnv()},
		{GET, env + "/traffic", "env.traffic", "tile.read", h.Traffic()},
		{GET, env + "/events", "env.events", "tile.read", h.EnvEvents()},
		{GET, env + "/logs", "env.logs", "tile.read", h.LogSearch()},
		{DELETE, env + "/logs", "env.logs.purge", "env.logs.purge", h.PurgeLogs()},
		{PATCH, env, "env.update", "env.write", h.UpdateEnv()},
		{PUT, env + "/from", "env.from", "env.write", h.SetEnvFrom()},
		{PUT, env + "/settings", "env.settings", "env.write", h.SetEnvSettings()},
		{DELETE, env, "env.delete", "env.write", h.DeleteEnv()},
		{GET, env + "/network", "env.network", "tile.read", h.EnvNetwork().Describe("Says whether the env's networks need the one-time upgrade that lets a tile run without internet, and which other envs restart with it.")},
		{POST, env + "/network-upgrade", "env.network-upgrade", "tile.write", h.UpgradeEnvNetwork().Describe("Rebuilds the env's networks on the closed-range layout and redeploys the tiles that ran on them; answers the redeploys.")},
		{GET, env + "/plan/:release", "promote.plan", "deployment.read", h.PlanPromote()},
		{POST, env + "/promote/:release", "promote.run", "env.write", h.Promote()},
		{GET, env + "/promote/:release/move-plan", "promote.move-plan", "placement.write", h.PlanPromoteMove()},
		{POST, env + "/promote/:release/move", "promote.move-run", "placement.write", h.StartPromoteMove()},
		{POST, env + "/rollback/:release", "promote.rollback", "env.write", h.Rollback()},
		{GET, env + "/sync-plan/:from", "sync.plan", "deployment.read", h.PlanEnvSync()},
		{POST, env + "/sync/:from", "sync.run", "env.write", h.EnvSync()},
		{GET, env + "/tiles", "tile.list", "tile.read", h.Tiles()},
		{POST, env + "/tiles", "tile.create", "tile.write", h.CreateTile()},
		{GET, env + "/operated", "operated.list", "tile.read", h.OperatedInstances().Describe("Lists the env's operated instances.")},
		{POST, env + "/operated", "operated.create", "tile.write", h.CreateOperatedTile().Describe("Creates an operated instance.")},
		{POST, env + "/operated/from-dump", "operated.from-dump", "tile.write", h.CreateOperatedFromDump().Describe("Creates an operated instance loaded from an uploaded dump.")},
		{POST, env + "/slices", "slice.create", "tile.write", h.CreateSliceTile().Describe("Creates a slice tile on an operated instance.")},

		// tiles
		{GET, tile, "tile.get", "tile.read", h.GetTile()},
		{PATCH, tile, "tile.update", "tile.write", h.UpdateTile()},
		{DELETE, tile, "tile.delete", "tile.write", h.DeleteTile()},
		{POST, tile + "/deploy", "tile.deploy", "tile.write", h.Deploy()},
		{POST, tile + "/rebuild", "tile.rebuild", "tile.write", h.RebuildTile()},
		{POST, tile + "/restart", "tile.restart", "tile.write", h.RestartTile()},
		{POST, tile + "/stop", "tile.stop", "tile.write", h.StopTile()},
		{POST, tile + "/start", "tile.start", "tile.write", h.StartTile()},
		{POST, tile + "/image-check", "tile.image-check", "tile.write", h.CheckTileImages()},
		{GET, tile + "/status", "tile.status", "tile.read", h.TileStatus()},
		{GET, tile + "/logs", "tile.logs", "tile.read", h.Logs()},
		{GET, tile + "/metrics", "tile.metrics", "tile.read", h.TileMetrics()},
		{GET, tile + "/logs/stream", "tile.logs-stream", "tile.read", h.LogStream()},
		{POST, tile + "/exec", "tile.exec", "tile.write", h.Exec()},
		{GET, tile + "/terminal", "tile.terminal", "tile.write", h.Terminal()},
		{GET, tile + "/forward", "tile.forward", "tile.write", h.Forward()},
		{GET, tile + "/jobs", "tile.jobs", "tile.read", h.TileJobs()},
		{POST, tile + "/run", "tile.run", "tile.write", h.RunTile()},
		{POST, tile + "/pause", "tile.pause", "tile.write", h.PauseTile()},
		{GET, tile + "/runs", "run.list", "tile.read", h.Runs()},
		{GET, tile + "/runs/:run", "run.get", "tile.read", h.Run()},
		{DELETE, tile + "/runs/:run", "run.stop", "tile.write", h.StopRun()},
		{GET, tile + "/domains", "domain.list", "tile.read", h.Domains()},
		{GET, tile + "/managed-domains", "domain.managed", "tile.read", h.TileDNSDomains()},
		{POST, tile + "/domains", "domain.attach", "domain.write", h.AttachDomain()},
		{PUT, tile + "/domains/:domain", "domain.update", "domain.write", h.UpdateDomain()},
		{PUT, tile + "/domains/:domain/raw-caddy", "domain.raw-caddy", "proxy.admin", h.SetRawCaddy()},
		{DELETE, tile + "/domains/:domain", "domain.detach", "domain.write", h.DetachDomain()},
		{GET, tile + "/domains/:domain/records", "domain.records", "tile.read", h.DomainRecords()},
		{POST, tile + "/domains/:domain/records", "domain.record-add", "domain.write", h.AddDomainRecord()},
		{DELETE, tile + "/domains/:domain/records/:record", "domain.record-rm", "domain.write", h.RemoveDomainRecord()},
		{PUT, tile + "/allow", "operated.allow", "operated.allow", h.SetOperatedAllow().Describe("Sets which stacks may bind slices of the instance.")},
		{PUT, tile + "/env-pairs", "operated.env-pairs", "tile.write", h.SetOperatedEnvPairs().Describe("Replaces the map of consumer env names to this stack's env names.")},
		{PUT, tile + "/pitr", "operated.pitr", "tile.write", h.SetPITR().Describe("Sets the recovery window and queues the redeploy that makes postgres archive or stop.")},
		{GET, tile + "/pitr", "operated.pitr-status", "tile.read", h.PITRStatus().Describe("Reads the instance's point-in-time recovery health.")},
		{GET, tile + "/health", "operated.health", "tile.read", h.PGHealthOf().Describe("Reads the newest health sample, top statements and pooler client counts.")},
		{GET, tile + "/settings", "operated.settings", "tile.read", h.PGSettings().Describe("Lists the instance's settings with where each value comes from.")},
		{PUT, tile + "/settings", "operated.settings-set", "tile.write", h.SetPGSettings().Describe("Sets and unsets the instance's own settings and applies them: a reload, or a restart job when one needs it.")},
		{GET, tile + "/standbys", "operated.standby-list", "tile.read", h.Standbys().Describe("Lists the instance's members: the primary, then its standbys.")},
		{POST, tile + "/standbys", "operated.standby-add", "placement.write", h.AddStandby().Describe("Makes the instance a standby on a node; it streams once the copy of the primary is done.")},
		{DELETE, tile + "/standbys/:standby", "operated.standby-rm", "tile.write", h.RemoveStandby().Describe("Removes a standby: its container, volume, slot and network.")},
		{POST, tile + "/standbys/:standby/rebuild", "operated.standby-rebuild", "tile.write", h.RebuildStandby().Describe("Makes a standby again on its node, for one whose slot was lost.")},
		{GET, tile + "/sync", "operated.sync", "tile.read", h.SyncOf().Describe("Reads the synchronous replication setup and whether writes are protected now.")},
		{PUT, tile + "/sync", "operated.sync-set", "tile.write", h.SetSync().Describe("Changes whether sync commits are on, the round trip limit and whether it is required.")},
		{PUT, tile + "/standbys/:standby/sync", "operated.standby-sync", "tile.write", h.SetStandbySync().Describe("Sets how the primary treats one standby: auto, always or never.")},
		{POST, tile + "/switchover", "operated.switchover", "placement.write", h.Switchover().Describe("Moves the primary to a standby while both run; refusals come before the job is queued.")},
		{POST, tile + "/switchover/abort", "operated.switchover-abort", "tile.write", h.AbortSwitchover().Describe("Gives up a switchover stuck before the promote; refused once the standby may be promoted.")},
		{PUT, tile + "/standbys/:standby/fence", "operated.standby-fence", "tile.write", h.FenceStandby().Describe("Fences or unfences a standby by hand.")},
		{POST, tile + "/failover", "operated.failover", "placement.write", h.PromoteStandby().Describe("Makes a standby the primary when the primary is down, once the old primary is known stopped.")},
		{GET, tile + "/version", "operated.version", "tile.read", h.PGVersion().Describe("Reads the postgres version, whether a newer minor is out and whether the major is end of life.")},
		{POST, tile + "/version", "operated.update", "tile.write", h.UpdatePGVersion().Describe("Moves the instance to the current minor of its major and restarts it there.")},
		{GET, tile + "/extensions", "operated.extensions", "tile.read", h.PGExtensions().Describe("Reads the instance's image, startup modules and extensions, with each one's installed and available version.")},
		{PUT, tile + "/extensions", "operated.extensions-set", "tile.write", h.SetPGExtensions().Describe("Changes the instance's image, startup modules or extensions; one that needs a restart returns a job.")},
		{POST, tile + "/extensions/plan", "operated.extensions-plan", "tile.write", h.PlanPGExtensions().Describe("Queues the plan of an extension change that needs a build; read it from the plan route when the job is done.")},
		{GET, tile + "/extensions/plan", "operated.extensions-plan-get", "tile.read", h.PGExtPlanOf().Describe("Reads the instance's last extension plan and its id.")},
		{POST, tile + "/extensions/apply", "operated.extensions-apply", "tile.write", h.ApplyPGExtPlan().Describe("Applies the reviewed plan by id; a plan out of date is refused, and one that restarts needs confirm.")},
		{GET, tile + "/slice-extensions", "slice.extensions", "tile.read", h.SliceExtensions().Describe("Reads a slice's extensions against the ones its instance allows.")},
		{PUT, tile + "/slice-extensions", "slice.extensions-set", "tile.write", h.SetSliceExtensions().Describe("Sets a slice's extensions; a provisioned slice returns its deploy job.")},
		{POST, tile + "/upgrade", "operated.upgrade", "tile.write", h.ChangePGMajor().Describe("Moves the instance to another major, or with check only asks whether it can.")},
		{POST, tile + "/rollback-upgrade", "operated.rollback-upgrade", "tile.write", h.RollbackPGUpgrade().Describe("Returns the instance to its previous major and the data it had then; later writes are lost.")},
		{POST, tile + "/restore", "operated.restore", "tile.write", h.RestoreInstance().Describe("Restores the instance to a time into a new tile next to it; the source is untouched.")},
		{POST, tile + "/accept-restore", "operated.accept-restore", "tile.write", h.PromoteRestore().Describe("Swaps a restored copy's data under its source instance.")},
		{PUT, tile + "/slice-access", "slice.access", "tile.write", h.SetSliceAccess().Describe("Sets a consumer's access to a slice: read, write or default.")},
		{PUT, tile + "/on-remove", "slice.on-remove", "tile.write", h.SetSliceOnRemove().Describe("Sets whether the slice's data is kept or dropped when it is removed.")},
		{PUT, tile + "/url", "slice.url", "tile.write", h.SetSliceURL().Describe("Sets whether a postgres slice's url points at the instance or its pooler.")},
		{PUT, tile + "/bucket", "slice.bucket", "tile.write", h.SetSliceBucket().Describe("Replaces a bucket slice's versioning, quota and CORS.")},
		{GET, tile + "/bucket-usage", "slice.usage", "tile.read", h.SliceUsage().Describe("Reads a bucket's current bytes and old-version bytes.")},
		{POST, tile + "/bucket-restore", "slice.restore", "tile.write", h.RestoreSlice().Describe("Queues a restore of a bucket to a past time; it copies back and never deletes.")},
		{GET, tile + "/bindings", "slice.bindings", "tile.read", h.Bindings().Describe("Lists the consumers bound to the slice.")},
		{GET, tile + "/slice", "slice.get", "tile.read", h.SliceOf().Describe("Reads the slice's details.")},
		{POST, tile + "/branch", "slice.branch", "tile.write", h.BranchSlice().Describe("Copies a postgres slice as of now into a new slice tile; the job loads the data.")},
		{GET, tile + "/slice-creds", "slice.creds", "tile.write", h.SliceCreds().Describe("Reveals the slice's own owner credentials, logged.")},
		{GET, tile + "/slice-forward", "slice.forward", "tile.write", h.SliceForward().Describe("Forwards to the postgres instance the slice lives on.")},

		// admin
		{GET, "/admin/orgs", "admin.orgs", "admin.read", h.AllOrgs()},
		{GET, "/admin/users", "admin.users", "user.admin", h.Users()},
		{PUT, "/admin/users/:user/admin", "admin.user-admin", "user.admin", h.SetAdmin()},
		{POST, "/admin/users/:user/disable", "admin.user-disable", "user.admin", h.DisableUser()},
		{POST, "/admin/users/:user/enable", "admin.user-enable", "user.admin", h.EnableUser()},
		{PUT, "/admin/users/:user/password", "admin.user-password", "user.admin", h.SetPassword()},
		{POST, "/admin/keys", "admin.key-mint", "user.admin", h.MintUnboundKey()},
		{GET, "/admin/keys", "admin.key-list", "user.admin", h.AllKeys()},
		{DELETE, "/admin/keys/:key", "admin.key-revoke", "user.admin", h.RevokeAnyKey()},
		{GET, "/admin/security-log", "admin.security-log", "audit.read", h.SecurityLog()},
		{POST, "/admin/join-tokens", "admin.join-token", "node.manage", h.CreateJoinToken()},
		{GET, "/admin/join-requests", "admin.join-requests", "node.manage", h.PendingJoins()},
		{POST, "/admin/join-requests/:node/confirm", "admin.join-confirm", "node.manage", h.ConfirmJoin()},
		{POST, "/admin/join-requests/:node/reject", "admin.join-reject", "node.manage", h.RejectJoin()},

		// nodes are admin-only hardware; members see placements
		{GET, "/nodes", "node.list", "node.manage", h.Nodes()},
		{GET, "/nodes/:node", "node.get", "node.manage", h.GetNode()},
		{GET, "/admin/placements", "admin.placements", "node.manage", h.Placements()},
		{POST, "/admin/placements", "admin.placement-create", "node.manage", h.CreatePlacement()},
		{PUT, "/admin/placements/:placement/open", "admin.placement-open", "node.manage", h.SetPlacementOpen()},
		{DELETE, "/admin/placements/:placement", "admin.placement-delete", "node.manage", h.DeletePlacement()},
		{GET, "/admin/placements/:placement/move-plan", "admin.placement-move-plan", "node.manage", h.PlacementMovePlan()},
		{POST, "/admin/placements/:placement/move", "admin.placement-move", "node.manage", h.MovePlacement()},
		{POST, "/admin/placements/:placement/retry", "admin.placement-retry", "node.manage", h.RetryPlacementMove()},
		{GET, "/admin/placements/:placement/move", "admin.placement-move-status", "node.manage", h.PlacementMove()},
		{GET, "/cluster", "cluster.status", "node.manage", h.Cluster()},
		{POST, "/registry/login", "registry.login", Self, h.RegistryLogin()},
		{PUT, "/admin/nodes/:node/tags", "admin.node-tags", "node.manage", h.TagNode()},
		{PUT, "/admin/nodes/:node/exit", "admin.node-exit", "node.manage", h.SetNodeExit()},
		{PUT, "/admin/nodes/:node/public-ip", "admin.node-public-ip", "node.manage", h.SetNodePublicIP()},
		{GET, "/admin/nodes/:node/address-plan", "admin.node-address-plan", "node.manage", h.NodeAddressPlan()},
		{POST, "/admin/nodes/:node/keep-address", "admin.node-address-keep", "node.manage", h.KeepNodeAddress()},
		{GET, "/admin/address-changes", "admin.address-changes", "node.manage", h.AddressChanges()},
		{POST, "/admin/address-changes/:change/move-now", "admin.address-move-now", "node.manage", h.MoveAddressNow()},
		{POST, "/admin/address-changes/:change/dismiss", "admin.address-dismiss", "node.manage", h.DismissAddressChange()},
		{GET, "/admin/node-defaults", "admin.node-defaults", "node.manage", h.NodeDefaults()},
		{GET, "/admin/default-ingress/plan", "admin.default-ingress-plan", "node.manage", h.DefaultIngressPlan()},
		{PUT, "/admin/default-ingress", "admin.default-ingress-set", "node.manage", h.SetDefaultIngress()},
		{PUT, "/admin/default-exit", "admin.default-exit-set", "node.manage", h.SetDefaultExit()},
		{POST, "/admin/nodes/:node/rejoin", "admin.node-rejoin", "node.manage", h.RejoinNode()},
		{POST, "/admin/nodes/:node/rotate", "admin.node-rotate", "node.manage", h.RotateNodeKeys()},
		{GET, "/admin/nodes/:node/metrics", "admin.node-metrics", "node.manage", h.NodeMetrics()},
		{GET, "/admin/nodes/:node/link-metrics", "admin.link-metrics", "node.manage", h.LinkMetrics()},
		{POST, "/admin/nodes/rotate", "admin.nodes-rotate", "node.manage", h.RotateAllKeys()},
		{GET, "/admin/key-rotation", "admin.key-rotation", "node.manage", h.KeyRotation()},
		{PUT, "/admin/key-rotation", "admin.key-rotation-set", "node.manage", h.SetKeyRotation()},
		{GET, "/admin/cluster-trust", "admin.cluster-trust", "node.manage", h.ClusterTrust()},
		{POST, "/admin/cluster-trust/rotate-root", "admin.root-rotate", "node.manage", h.RotateRoot()},
		{POST, "/admin/cluster-trust/finish-rollover", "admin.root-finish", "node.manage", h.FinishRollover()},
		{POST, "/admin/cluster-trust/break-glass", "admin.break-glass", "node.manage", h.BreakGlass()},
		{POST, "/admin/cluster-trust/revoke-controller-cert", "admin.controller-cert-revoke", "node.manage", h.RevokeControllerCert()},
		{POST, "/admin/nodes/:node/forget", "admin.node-forget", "node.manage", h.ForgetNode()},
		{GET, "/admin/nodes/:node/forget-plan", "admin.node-forget-plan", "node.manage", h.ForgetPlan()},
		{DELETE, "/admin/nodes/:node", "admin.node-remove", "node.manage", h.RemoveNode()},
		{POST, "/admin/nodes/:node/backup", "admin.node-backup", "node.manage", h.BackupNode()},
		{GET, "/admin/nodes/:node/backups", "admin.node-backups", "node.manage", h.NodeBackups()},
		// a node's disk (phase 1 and 2 verbs)
		{GET, "/admin/nodes/:node/disk", "admin.node-disk", "node.manage", h.NodeDisk()},
		{POST, "/admin/nodes/:node/disk", "admin.node-disk-add", "node.manage", h.AddNodeFolder()},
		{POST, "/admin/nodes/:node/disk/probe", "admin.node-disk-probe", "node.manage", h.ProbeNodeFolder()},
		{POST, "/admin/nodes/:node/disk/check", "admin.node-disk-check", "node.manage", h.CheckNodeDisk()},
		{POST, "/admin/nodes/:node/disk/devices", "admin.node-disk-devices", "node.manage", h.NodeDevices()},
		{POST, "/admin/nodes/:node/disk/add-device", "admin.node-disk-add-device", "node.manage", h.AddNodeDevice()},
		{POST, "/admin/nodes/:node/disk/grow", "admin.node-disk-grow", "node.manage", h.GrowNodeDisk()},
		{GET, "/admin/nodes/:node/disk/adopt-plan", "admin.node-disk-adopt-plan", "node.manage", h.PlanDiskAdopt()},
		{POST, "/admin/nodes/:node/disk/adopt", "admin.node-disk-adopt", "node.manage", h.AdoptDisk()},
		{POST, "/admin/nodes/:node/disk/adopt-discard", "admin.node-disk-adopt-discard", "node.manage", h.DiscardAdoptCopy()},
		{GET, "/admin/nodes/:node/disk/move-all-plan", "admin.node-disk-move-all-plan", "node.manage", h.PlanMoveAllToDisk()},
		{POST, "/admin/nodes/:node/disk/move-all", "admin.node-disk-move-all", "node.manage", h.MoveAllToDisk()},
		{GET, "/admin/nodes/:node/disk/panel-db", "admin.node-disk-panel-db", "node.manage", h.PanelDBState()},
		{GET, "/admin/nodes/:node/disk/move-panel-plan", "admin.node-disk-move-panel-plan", "node.manage", h.PlanMovePanelDB()},
		{POST, "/admin/nodes/:node/disk/move-panel", "admin.node-disk-move-panel", "node.manage", h.MovePanelDB()},
		{POST, "/admin/nodes/:node/disk/remove-panel-copy", "admin.node-disk-remove-panel-copy", "node.manage", h.RemovePanelDBCopy()},
		{GET, "/admin/nodes/:node/disk/move-observe-plan", "admin.node-disk-move-observe-plan", "node.manage", h.PlanMoveObserve()},
		{POST, "/admin/nodes/:node/disk/move-observe", "admin.node-disk-move-observe", "node.manage", h.MoveObserve()},
		{GET, "/admin/node-disks/:disk/forget-plan", "admin.node-disk-forget-plan", "node.manage", h.PlanDiskForget()},
		{POST, "/admin/node-disks/:disk/forget", "admin.node-disk-forget", "node.manage", h.ForgetNodeDisk()},
		{GET, org + "/lost-envs", "env.lost", "org.read", h.LostEnvs()},
		{GET, "/admin/pg-extensions", "admin.pg-extension-list", "admin.read", h.PGRecipes().Describe("Lists the built-in and admin-added postgres extension recipes.")},
		{PUT, "/admin/pg-extensions/:name", "admin.pg-extension-set", "serverdefaults.set", h.SetPGRecipe().Describe("Adds or rewrites a recipe, or switches a built-in on or off.")},
		{DELETE, "/admin/pg-extensions/:name", "admin.pg-extension-delete", "serverdefaults.set", h.DeletePGRecipe().Describe("Removes an admin recipe, or a built-in's switch-off row.")},

		// outside operators: an engine defined by a reviewed YAML file, shared with named orgs or all of them
		{GET, "/admin/operators", "admin.operator-list", "admin.read", h.ListOperators().Describe("Lists the imported operators with their current revision and who may use them.")},
		{GET, "/admin/operators/:name", "admin.operator-show", "admin.read", h.ShowOperator().Describe("Shows an operator: its current file in full, its revisions, how many instances run each, and which instances run it. ?revision=N adds that revision's file.")},
		{POST, "/admin/operators/review", "admin.operator-review", "serverdefaults.set", h.ReviewOperator().Describe("Reads an operator file, given as text with its source (paste, upload or cli) or as a link, and says what it does. Stores nothing.")},
		{POST, "/admin/operators", "admin.operator-import", "serverdefaults.set", h.ImportOperator().Describe("Imports the file that was reviewed as a new operator, or as a new revision with update set.")},
		{PUT, "/admin/operators/:name/sharing", "admin.operator-share", "serverdefaults.set", h.ShareOperator().Describe("Sets which orgs may use the operator: all of them, or the listed ones.")},
		{DELETE, "/admin/operators/:name", "admin.operator-remove", "serverdefaults.set", h.RemoveOperator().Describe("Removes an operator and its revisions; refused while an instance runs one, and lists those instances.")},

		{GET, "/admin/host-grants", "admin.host-grants", "admin.read", h.HostGrants()},
		{GET, "/admin/dest-grants", "admin.dest-grants", "admin.read", h.DestGrants()},
		{POST, "/admin/dest-grants/:dest/approve", "admin.dest-grant-approve", "hostgrant.approve", h.ApproveDestGrant()},
		{POST, "/admin/dest-grants/:dest/revoke", "admin.dest-grant-revoke", "hostgrant.approve", h.RevokeDestGrant()},
		{GET, "/admin/images", "admin.images", "admin.read", h.Images()},
		{POST, "/admin/image-check", "admin.image-check", "container.admin", h.CheckAllImages()},
		{GET, "/admin/registry", "admin.registry", "admin.read", h.RegistryOverview()},
		{POST, "/admin/registry/clean", "admin.registry-clean", "container.admin", h.CleanRegistry()},
		{GET, "/admin/observe", "admin.observe", "admin.read", h.ObserveStatus()},
		{GET, "/admin/jobs", "admin.jobs", "admin.read", h.Jobs()},
		{GET, "/admin/jobs/:job", "admin.job-get", "admin.read", h.GetJob()},
		{GET, "/admin/jobs/:job/log", "admin.job-log", "admin.read", h.PollJob()},
		{GET, "/admin/jobs/:job/events", "admin.job-events", "admin.read", h.JobEvents()},
		{POST, "/admin/jobs/:job/cancel", "admin.job-cancel", "container.admin", h.CancelJob()},
		{GET, "/admin/version", "admin.version", "admin.read", h.Version()},
		{GET, "/admin/upgrade", "admin.upgrade-check", "admin.read", h.CheckUpgrade()},
		{POST, "/admin/upgrade", "admin.upgrade", "container.admin", h.Upgrade()},
		{POST, "/admin/upgrade/workers", "admin.upgrade-workers", "container.admin", h.UpgradeWorkers()},
		{GET, "/admin/panel-backups", "admin.panel-backups", "admin.read", h.PanelBackups()},
		{POST, "/admin/panel-backups", "admin.panel-backup", "container.admin", h.PanelBackupNow()},
		{POST, "/admin/proxy/sync", "admin.proxy-sync", "proxy.admin", h.SyncProxy()},
		{GET, "/admin/settings/:setting", "admin.setting-get", "admin.read", h.Setting()},
		{PUT, "/admin/settings/:setting", "admin.setting-set", "serverdefaults.set", h.SetSetting()},
		{GET, "/admin/alerts", "admin.alerts", "admin.read", h.Alerts()},
		{PUT, "/admin/alerts", "admin.alerts-set", "serverdefaults.set", h.SetAlerts()},
		{DELETE, "/admin/alerts", "admin.alerts-clear", "serverdefaults.set", h.ClearAlerts()},
		{POST, "/admin/alerts/test", "admin.alerts-test", "serverdefaults.set", h.TestAlert()},
		{GET, "/admin/defaults", "admin.defaults", "admin.read", h.SettingDefaults()},
		{PATCH, "/admin/defaults", "admin.defaults-set", "serverdefaults.set", h.SetSettingDefaults()},
		{GET, "/admin/backup-dests", "admin.dest-list", "admin.read", h.GlobalBackupDests()},
		{POST, "/admin/backup-dests", "admin.dest-create", "serverdefaults.set", h.CreateGlobalBackupDest()},
		{PUT, "/admin/backup-dests/:dest", "admin.dest-update", "serverdefaults.set", h.UpdateGlobalBackupDest()},
		{DELETE, "/admin/backup-dests/:dest", "admin.dest-delete", "serverdefaults.set", h.DeleteGlobalBackupDest()},
		{GET, "/admin/domain-resources", "admin.domain-resource-list", "admin.read", h.AllDomainResources()},
		{POST, "/admin/domain-resources", "admin.domain-resource-create", "serverdefaults.set", h.CreateInstanceDomainResource()},
		{PATCH, "/admin/domain-resources/:resource", "admin.domain-resource-update", "serverdefaults.set", h.UpdateDomainResource()},
		{DELETE, "/admin/domain-resources/:resource", "admin.domain-resource-delete", "serverdefaults.set", h.DeleteDomainResource()},
		{GET, "/admin/routes", "admin.route-list", "route.admin", h.Routes()},
		{POST, "/admin/routes", "admin.route-create", "route.admin", h.CreateRoute()},
		{DELETE, "/admin/routes/:route", "admin.route-delete", "route.admin", h.DeleteRoute()},

		// the server config file (stackr-server.yml); admin only. A plan by
		// id has no org here: the verb is admin-level, as /admin/jobs/:job.
		{GET, "/admin/config-repo", "admin.config-repo-get", "admin.read", h.ServerConfigRepo()},
		{PUT, "/admin/config-repo", "admin.config-repo", "serverconfig.bind", h.SetServerConfigRepo()},
		{POST, "/admin/config/plan", "admin.config-plan", "serverconfig.bind", h.PlanServerConfig()},
		{POST, "/admin/config/plan-file", "admin.config-plan-file", "serverconfig.bind", h.PlanServerFile()},
		{POST, "/admin/config/plan-preview", "admin.config-plan-preview", "serverconfig.bind", h.PreviewServerConfig()},
		{GET, "/admin/config/plans", "admin.config-plans", "admin.read", h.ServerPlans()},
		{GET, "/admin/config/plans/:plan", "admin.config-plan-get", "admin.read", h.ServerPlan()},
		{POST, "/admin/config/plans/:plan/approve", "admin.config-plan-approve", "serverplan.approve", h.ApproveServerPlan()},
		{POST, "/admin/config/plans/:plan/reject", "admin.config-plan-reject", "serverplan.approve", h.RejectServerPlan()},
		{GET, "/admin/config/export", "admin.config-export", "admin.read", h.ExportServerConfig()},

		// server connectors: no org, shared with named orgs or all of them
		{GET, "/admin/connectors", "admin.connector-list", "admin.read", h.ServerConnectors()},
		{PATCH, "/admin/connectors/:connector", "admin.connector-update", "connector.admin", h.UpdateServerConnector()},
		{PUT, "/admin/connectors/:connector/shares", "admin.connector-share", "connector.admin", h.ShareConnector()},
		{DELETE, "/admin/connectors/:connector", "admin.connector-delete", "connector.admin", h.DeleteServerConnector()},
		{GET, "/admin/mail", "admin.mail", "connector.admin", h.Mail()},
		{POST, "/admin/mail/test", "admin.mail-test", "connector.admin", h.TestMail()},
		// server DNS connectors: each managed domain says which orgs may use it;
		// one is removed like any server connector (DELETE /admin/connectors/:connector)
		{GET, "/admin/dns-connectors", "admin.dns-list", "connector.admin", h.DNSConnectors(v1.ServerLevel)},
		{GET, "/admin/dns-connectors/:connector/domains", "admin.dns-domains", "connector.admin", h.DNSDomains(v1.ServerLevel)},
		{PUT, "/admin/dns-connectors/:connector/domains/:zone", "admin.dns-manage", "connector.admin", h.ManageDNSDomain(v1.ServerLevel)},
		{PUT, "/admin/dns-connectors/:connector/domains/:zone/tile-ingress", "admin.dns-tile-ingress", "connector.admin", h.SetDNSDomainTileIngress(v1.ServerLevel)},
		{DELETE, "/admin/dns-connectors/:connector/domains/:zone", "admin.dns-unmanage", "connector.admin", h.UnmanageDNSDomain(v1.ServerLevel)},
		{POST, "/admin/dns-connectors/:connector/domains/:zone/takeover", "admin.dns-takeover", "connector.admin", h.TakeOverDNSDomain(v1.ServerLevel)},
		{GET, "/admin/dns-connectors/:connector/domains/:zone/plan", "admin.dns-plan", "connector.admin", h.PlanDNSDomain(v1.ServerLevel)},
		{GET, "/admin/dns-connectors/:connector/domains/:zone/rescope", "admin.dns-rescope-plan", "connector.admin", h.PlanRescopeDNSDomain(v1.ServerLevel)},
		{POST, "/admin/dns-connectors/:connector/domains/:zone/rescope", "admin.dns-rescope", "connector.admin", h.RescopeDNSDomain(v1.ServerLevel)},
		{GET, "/admin/dns-connectors/:connector/domains/:zone/records", "admin.dns-records", "connector.admin", h.DNSDomainRecords(v1.ServerLevel)},
		{POST, "/admin/dns-connectors/:connector/domains/:zone/records", "admin.dns-record-add", "connector.admin", h.AddDNSDomainRecord(v1.ServerLevel)},
		{DELETE, "/admin/dns-connectors/:connector/domains/:zone/records/:record", "admin.dns-record-rm", "connector.admin", h.RemoveDNSDomainRecord(v1.ServerLevel)},
		// the Domains page: every managed domain and the records stackr wrote
		// installed connectors: the server's (admin)
		{GET, "/admin/connector-installs", "admin.xconn-list", "connector.admin", h.ConnectorInstalls(v1.ServerLevel)},
		{POST, "/admin/connector-installs/plan", "admin.xconn-plan", "connector.admin", h.ServerPlanConnectorInstall()},
		{POST, "/admin/connector-installs", "admin.xconn-install", "connector.admin", h.ServerInstallConnector()},
		{GET, "/admin/connector-installs/nodes", "admin.xconn-nodes", "connector.admin", h.ConnectorNodes(v1.ServerLevel)},
		{GET, "/admin/connector-installs/:install", "admin.xconn-show", "connector.admin", h.ConnectorInstall(v1.ServerLevel)},
		{POST, "/admin/connector-installs/:install/update-plan", "admin.xconn-update-plan", "connector.admin", h.PlanConnectorUpdate(v1.ServerLevel)},
		{POST, "/admin/connector-installs/:install/update", "admin.xconn-update", "connector.admin", h.UpdateConnectorVersion(v1.ServerLevel)},
		{PUT, "/admin/connector-installs/:install/limits", "admin.xconn-limits", "connector.admin", h.SetConnectorLimits(v1.ServerLevel)},
		{PUT, "/admin/connector-installs/:install/node", "admin.xconn-move", "connector.admin", h.MoveConnector(v1.ServerLevel)},
		{DELETE, "/admin/connector-installs/:install", "admin.xconn-remove", "connector.admin", h.RemoveConnectorInstall(v1.ServerLevel)},
		{POST, "/admin/connector-installs/:install/remove-plan", "admin.xconn-remove-plan", "connector.admin", h.PlanConnectorRemoval(v1.ServerLevel)},
		{POST, "/admin/connector-installs/:install/remove", "admin.xconn-remove-start", "connector.admin", h.StartConnectorRemoval(v1.ServerLevel)},
		{POST, "/admin/connector-installs/:install/lifecycle/retry", "admin.xconn-lifecycle-retry", "connector.admin", h.RetryConnectorLifecycle(v1.ServerLevel)},
		{POST, "/admin/connector-installs/:install/lifecycle/confirm-step", "admin.xconn-lifecycle-confirm-step", "connector.admin", h.ConfirmConnectorLifecycleStep(v1.ServerLevel)},
		{POST, "/admin/connector-installs/:install/lifecycle/resume", "admin.xconn-lifecycle-resume", "connector.admin", h.ResumeConnectorLifecycle(v1.ServerLevel)},
		{POST, "/admin/connector-installs/:install/lifecycle/force-remove", "admin.xconn-lifecycle-force-remove", "connector.admin", h.ForceConnectorRemoval(v1.ServerLevel)},
		{GET, "/admin/tailscale", "admin.tailscale", "connector.admin", h.TailscaleStatus()},
		{POST, "/admin/tailscale/headscale-applied", "admin.tailscale-applied", "connector.admin", h.ApplyHeadscaleRecords()},
		{POST, "/admin/tailscale/uninstall", "admin.tailscale-uninstall", "connector.admin", h.UninstallTailscale()},
		// connector lists: where the server's connectors are offered from
		{GET, "/admin/catalogs", "admin.catalog-list", "connector.admin", h.CatalogLists()},
		{POST, "/admin/catalogs", "admin.catalog-add", "connector.admin", h.AddCatalogList()},
		{PATCH, "/admin/catalogs/:list", "admin.catalog-edit", "connector.admin", h.PatchCatalogList()},
		{POST, "/admin/catalogs/:list/refresh", "admin.catalog-refresh", "connector.admin", h.RefreshCatalogList()},
		{DELETE, "/admin/catalogs/:list", "admin.catalog-rm", "connector.admin", h.RemoveCatalogList()},
		{GET, "/admin/catalog", "admin.catalog-search", "connector.admin", h.SearchCatalogs(v1.ServerLevel)},

		{GET, "/admin/managed-domains", "admin.dns-managed-list", "admin.read", h.ManagedDomains(v1.ServerLevel)},
		{GET, "/admin/managed-domains/:zone", "admin.dns-managed-get", "admin.read", h.ManagedDomain(v1.ServerLevel)},
	}
}

// scoped are the routes that exist once per params/volumes scope.
func scoped(h *v1.H) []Route {
	var out []Route
	for _, s := range []struct {
		base, name  string
		at          v1.At
		read, write authz.Verb // masked listing; secrets, set and delete
		volumes     bool
	}{
		{org, "org", v1.AtOrg, "tile.read", "variable.write", true},
		{org + "/tiers/:tier", "tier", v1.AtTier(h), "tile.read", "variable.write", false},
		{org + "/pr", "org-pr", v1.AtOrgPR, "tile.read", "variable.write", false},
		{stack + "/pr", "stack-pr", v1.AtStackPR, "tile.read", "variable.write", false},
		{env, "env", v1.AtEnv, "tile.read", "variable.write", true},
		// the server scope: admin only, no volumes; only the server file reads it
		{"/admin", "admin", v1.AtServer, "admin.read", "serverparams.write", false},
	} {
		rs := []Route{
			{http.MethodGet, s.base + "/params", s.name + ".params", s.read, h.Params(s.at)},
			{http.MethodGet, s.base + "/params/secrets", s.name + ".secrets", s.write, h.Secrets(s.at)},
			{http.MethodPatch, s.base + "/params", s.name + ".params-set", s.write, h.SetParams(s.at)},
			{http.MethodDelete, s.base + "/params/:collection/:name", s.name + ".param-delete", s.write, h.DeleteParam(s.at)},
		}
		if s.name == "tier" { // a tier slug the org lacks is a 404, not an empty scope
			for i := range rs {
				rs[i].E = h.InTier(rs[i].E)
			}
		}
		out = append(out, rs...)
		if s.volumes {
			out = append(out,
				Route{http.MethodGet, s.base + "/volumes", s.name + ".volumes", "org.read", h.Volumes(s.at)},
				Route{http.MethodPost, s.base + "/volumes", s.name + ".volume-declare", "tile.write", h.DeclareVolume(s.at)},
			)
		}
	}
	// the stack has volumes but no params of its own: env and pr blocks hold them
	return append(out,
		Route{http.MethodGet, stack + "/volumes", "stack.volumes", "org.read", h.Volumes(v1.AtStack)},
		Route{http.MethodPost, stack + "/volumes", "stack.volume-declare", "tile.write", h.DeclareVolume(v1.AtStack)},
	)
}

// placement are the routes that exist once per scope: pins (org, stack and
// env; the env's moves it), the ingress placement and the exit list (org,
// stack, env and tile). All name placements, never nodes.
func placement(h *v1.H) []Route {
	out := []Route{
		{http.MethodGet, org + "/placements", "org.placements", "org.read", h.OrgPlacements()},
		{http.MethodGet, env + "/pin", "env.pin", "org.read", h.Pin(v1.AtEnv)},
		{http.MethodGet, env + "/pin-plan", "env.pin-plan", "placement.write", h.EnvPinPlan()},
		{http.MethodPut, env + "/pin", "env.pin-set", "placement.write", h.SetEnvPin()},
		{http.MethodPost, env + "/backup-move/plan", "env.backup-move-plan", "placement.write", h.PlanBackupEnvMove()},
		{http.MethodPost, env + "/backup-move", "env.backup-move-start", "placement.write", h.StartBackupEnvMove()},
		{http.MethodGet, env + "/backup-move", "env.backup-move-status", "org.read", h.BackupEnvMoveStatus()},
		{http.MethodPost, env + "/backup-move/cancel", "env.backup-move-cancel", "placement.write", h.CancelBackupEnvMove()},
		{http.MethodGet, env + "/backup-move/repair-plan", "env.backup-move-repair-plan", "env.move.recover", h.PlanBackupMoveRepair()},
		{http.MethodPost, env + "/backup-move/recover", "env.backup-move-recover", "env.move.recover", h.RecoverBackupEnvMove()},
	}
	for _, s := range []struct {
		base, name string
		at         v1.At
		pin        bool
	}{
		{org, "org", v1.AtOrg, true},
		{stack, "stack", v1.AtStack, true},
		{env, "env", v1.AtEnv, false},
		{tile, "tile", v1.AtTile, false},
	} {
		out = append(out,
			Route{http.MethodGet, s.base + "/ingress", s.name + ".ingress", "org.read", h.Ingress(s.at)},
			Route{http.MethodPut, s.base + "/ingress", s.name + ".ingress-set", "placement.write", h.SetIngress(s.at)},
			Route{http.MethodGet, s.base + "/exits", s.name + ".exits", "org.read", h.Exits(s.at)},
			Route{http.MethodPut, s.base + "/exits", s.name + ".exits-set", "placement.write", h.SetExits(s.at)},
		)
		if s.pin {
			out = append(out,
				Route{http.MethodGet, s.base + "/pin", s.name + ".pin", "org.read", h.Pin(s.at)},
				Route{http.MethodPut, s.base + "/pin", s.name + ".pin-set", "placement.write", h.SetPin(s.at)},
				Route{http.MethodGet, s.base + "/pin-plan", s.name + ".pin-plan", "placement.write", h.PinPlan(s.at)},
			)
		}
	}
	return out
}
