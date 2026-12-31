// Package securitylog owns security_events: the append only record of
// logins, keys, elevated grants and secret reveals. It only appends and
// reads; the orchestrator calls Append on a leaf bound to the same
// transaction as the act, so a failed append rolls the act back.
package securitylog

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Actions.
const (
	LoginOK              = "login.ok"
	LoginBad             = "login.bad"     // wrong password, unknown email or disabled account
	LoginLimited         = "login.limited" // refused by the rate limit
	KeyMint              = "key.mint"
	KeyRevoke            = "key.revoke"
	KeyRotate            = "key.rotate"         // a key got a new secret
	PasswordChange       = "password.change"    // a user changed their own password
	PasswordSet          = "password.set"       // an admin set a user's password (target: the user)
	PasswordResetAsk     = "password.reset_ask" // a reset link was asked for (target: email; detail "limited" when the limit held it back)
	PasswordReset        = "password.reset"     // a user set a new password through a reset link
	PasswordRefused      = "password.refused"   // a password prompt was answered wrong or limited (detail: the prompt)
	JobQueue             = "job.queue"          // a deploy, promote, rollback, restart, delete ... was queued (detail: kind)
	OrgDelete            = "org.delete"
	StackDelete          = "stack.delete"
	EnvDelete            = "env.delete"
	EnvNetworkUpgrade    = "env.network_upgrade" // an env's networks were rebuilt on the closed-range layout (detail: networks)
	ParamSet             = "param.set"           // detail: scope and entry names, never values
	ParamDelete          = "param.delete"        // detail: scope and entry name
	DomainAttach         = "domain.attach"
	DomainUpdate         = "domain.update"
	DomainDetach         = "domain.detach"
	DomainRawCaddy       = "domain.raw_caddy" // the generated route was replaced or restored
	MemberRole           = "member.role"
	MemberRemove         = "member.remove"
	GrantApprove         = "grant.approve"
	ConnectorServer      = "connector.server"  // an org connector moved up to the server (detail: org)
	ConnectorInstall     = "connector.install" // an outside connector was installed (detail: level, image, digest, node)
	ConnectorUpdate      = "connector.update"  // an installed connector got a new version (detail: image, digest)
	ConnectorMove        = "connector.move"    // an installed connector moved to another node (detail: from, to)
	ConnectorRemove      = "connector.remove"  // an installed connector was removed (detail: image, digest)
	ConnectorLimits      = "connector.limits"  // an installed connector's limits changed (detail: memory, cpu)
	CatalogAdd           = "catalog.add"       // a connector list was added (detail: name, host)
	CatalogAddress       = "catalog.address"   // a connector list got another address (detail: name, host)
	CatalogSwitch        = "catalog.switch"    // a connector list was switched on or off (detail: name, host, on)
	CatalogRemove        = "catalog.remove"    // a connector list was removed (detail: name, host)
	GrantRevoke          = "grant.revoke"
	GrantFwdCut          = "grant.fwd_cut" // the watch cut extra forward auth approvals of one host and port (system; detail: kept, cut)
	SecretReveal         = "secrets.reveal"
	SliceBranch          = "slice.branch"     // a slice was copied as of now (detail: source, target, instance)
	InstanceRestore      = "instance.restore" // an instance was restored to a time into a new tile (detail: source, target, at)
	InstancePromote      = "instance.promote" // a restored copy took over its source's data (detail: copy, source, at)
	InstanceMajor        = "instance.major"   // an instance moved to another postgres major (detail: from, to, how)
	NodeBootstrap        = "node.bootstrap"   // the controller row was made
	RegistryToken        = "registry.token"   // the registry front issued a token
	CertIssue            = "cert.issue"       // the cluster CA signed a certificate
	MoveStart            = "move.start"
	MoveFinish           = "move.finish"
	NodeRecover          = "node.recover"           // a worker fetched its mesh through the panel, or was refused
	NodeKeyRotate        = "node.key_rotate"        // a node's mesh and exit keys were replaced
	NodeCertRenew        = "node.cert_renew"        // a worker renewed its node cert (over the tunnel or the panel)
	ControllerCertRenew  = "cert.controller_renew"  // the controller swapped to a new cert; the old serial left the allow list
	ControllerCertRevoke = "cert.controller_revoke" // an admin replaced the controller cert now and revoked the old one
	RegistryClean        = "registry.clean"         // a registry sweep finished (the schedule or "Clean up now")
	CABreakGlass         = "ca.break_glass"         // the cluster root and every mesh key were wiped (start, then done)
	NodeRejoined         = "node.rejoined"          // a worker came back after a rejoin command was confirmed
	RootRolloverStart    = "root.rollover_start"    // a new cluster root was made; old and new are both trusted
	RootRolloverPush     = "root.rollover_push"     // the trust list went to the workers
	RootRolloverNode     = "root.rollover_node"     // a worker was marked needs-rejoin by a forced finish
	RootRolloverFinish   = "root.rollover_finish"   // the old root was dropped (detail says whether forced)
	ConnectorRefused     = "connector.refused"      // an outside connector's call was turned away (detail: why, never the token)
	ConnectorWarn        = "connector.warn"         // an outside connector opened a banner warning (detail: name)
	ConnectorWarnClear   = "connector.warn_clear"   // an outside connector cleared a banner warning (detail: name)
	DNSProofPass         = "dns.proof_pass"         // a connector's zone was proven the org's before it was managed (detail: connector, org)
	DNSProofFail         = "dns.proof_fail"         // the proof of a zone failed and nothing was managed (detail: connector, org, why)
	ProblemDismiss       = "problem.dismiss"        // a banner problem or group was hidden (target: its key; detail: how many)
	ConnectorRefresh     = "connector.refresh"      // an outside connector asked for its connections to be checked again
	NodeShellRefused     = "node.shell_refused"     // a node shell was turned away (detail: why, node name)
	NodeShellOpen        = "node.shell_open"        // a node shell's helper is up (detail: shell id, node name)
	NodeShellClose       = "node.shell_close"       // a node shell ended (detail: shell id, duration, exit code, reason)
	NodeShellSetting     = "node.shell_setting"     // the node shell switch really changed (detail: on or off, panel or server file)
	UserAdmin            = "user.admin"             // a user was made or unmade admin (detail: granted or removed)
	UserEnable           = "user.enable"            // a user's account was turned back on
	UserDisable          = "user.disable"           // a user's account was turned off
)

// Event is what a caller records; Append stamps the id and time.
type Event = store.SecurityEvent

// Filter narrows List.
type Filter = store.SecurityFilter

type Leaf struct{ rows store.SecurityEventStore }

func New(rows store.SecurityEventStore) *Leaf { return &Leaf{rows: rows} }

// Append writes one event.
func (l *Leaf) Append(ctx context.Context, e Event) error {
	e.ID, e.At = uuid.NewString(), time.Now().UTC()
	return l.rows.Create(ctx, e)
}

// List is the matching events, newest first.
func (l *Leaf) List(ctx context.Context, f Filter) ([]Event, error) {
	return l.rows.Find(ctx, f)
}
