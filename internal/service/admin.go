package service

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/flow/upgrade"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/hostgrant"

	"github.com/FyrmForge/hamr/pkg/email"

	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/serverconfig"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/settings"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/user"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

type (
	APIKey = store.APIKey
	Knob   = settings.Knob
	// SettingsBlob is one rung of the settings cascade.
	SettingsBlob = settings.Settings
)

// ---- users and keys ----

func (o *Orchestrator) Users(ctx context.Context) ([]User, error) { return o.users.List(ctx) }

// ChangePassword is the user's own change. The current password has its own
// limit: one per panel session (sessionID), and one for every API key of the
// user when sessionID is "". The row commits with the change or the change
// does not happen.
func (o *Orchestrator) ChangePassword(ctx context.Context, userID, sessionID, current, next string, meta RequestMeta) error {
	limit := userID + "/key"
	if sessionID != "" {
		limit = userID + "/" + sessionID
	}
	var old, hash string
	err := o.guardPasswordKey(ctx, limit, userID, "change password", "current_password", meta, func() (err error) {
		old, hash, err = o.users.HashChange(ctx, userID, current, next)
		return err
	})
	if err != nil {
		return err
	}
	by, key := store.ActorFrom(ctx)
	err = o.store.Tx(ctx, func(tx store.Tx) error {
		if err := user.New(tx.Users, tx.Sessions, tx.APIKeys).ReplaceHash(ctx, userID, old, hash); err != nil {
			return err
		}
		if err := o.resets(tx).EndAllFor(ctx, userID); err != nil {
			return err
		}
		return audit(tx).Append(ctx, securitylog.Event{
			Action: securitylog.PasswordChange, ActorID: by, KeyID: key, TargetKind: "user", TargetID: userID,
			IP: meta.IP, UserAgent: meta.agent(),
		})
	})
	if err != nil {
		return err
	}
	o.accessChanged(userID)
	if u, uerr := o.users.Get(ctx, userID); uerr == nil {
		o.sendMail(ctx, email.Addr(u.Name, u.Email), "password changed", o.changedByYouMail(ctx, time.Now()))
	}
	return nil
}

// SetTheme is the user's own look: system, light or dark.
func (o *Orchestrator) SetTheme(ctx context.Context, userID, theme string) error {
	return o.users.SetTheme(ctx, userID, theme)
}

// SetTimeZone is the zone the user reads times in, empty for the browser's.
func (o *Orchestrator) SetTimeZone(ctx context.Context, userID, zone string) error {
	return o.users.SetTimeZone(ctx, userID, zone)
}

// SetPassword is the admin reset. The user is told by mail which admin did
// it. With no actor in ctx (an internal caller; the API and CLI carry one)
// nothing is mailed. The row always commits with the reset: the node shell's
// 24 hour hold reads it.
func (o *Orchestrator) SetPassword(ctx context.Context, userID, next string) error {
	hash, err := user.HashPassword(next)
	if err != nil {
		return err
	}
	by, key := store.ActorFrom(ctx)
	meta := metaFrom(ctx)
	err = o.store.Tx(ctx, func(tx store.Tx) error {
		if err := user.New(tx.Users, tx.Sessions, tx.APIKeys).SetHash(ctx, userID, hash); err != nil {
			return err
		}
		if err := o.resets(tx).EndAllFor(ctx, userID); err != nil {
			return err
		}
		return audit(tx).Append(ctx, securitylog.Event{
			Action: securitylog.PasswordSet, ActorID: by, KeyID: key, TargetKind: "user", TargetID: userID,
			IP: meta.IP, UserAgent: meta.agent(),
		})
	})
	if err != nil {
		return err
	}
	o.accessChanged(userID)
	if by == "" {
		return nil
	}
	if u, err := o.users.Get(ctx, userID); err == nil {
		if admin, err := o.users.Get(ctx, by); err == nil {
			o.sendMail(ctx, email.Addr(u.Name, u.Email), "password changed", o.changedByAdminMail(ctx, whoName(admin), time.Now()))
		}
	}
	return nil
}

// MintKey makes an API key bound to orgID with the minter's live role
// there (B36); orgID "" is an unbound key, which only a stackr admin mints
// here (anyone gets one from stkr login, ExchangeCLICode). level is the optional
// ceiling (viewer|member|owner|admin) and stack an optional stack slug in the
// org; the ceiling may not exceed the minter's role. The token is shown once.
func (o *Orchestrator) MintKey(ctx context.Context, by *Principal, orgID, name, level, stack string) (string, APIKey, error) {
	return o.MintKeyUntil(ctx, by, orgID, name, level, stack, nil)
}

// MintKeyUntil is MintKey for a key that stops working at expires (nil = never).
func (o *Orchestrator) MintKeyUntil(ctx context.Context, by *Principal, orgID, name, level, stack string, expires *time.Time) (string, APIKey, error) {
	// a stack key mints nothing; a capped key cannot mint past its own
	// ceiling (no level = no ceiling)
	if acc := by.Access; orgID == "" && (!acc.Admin || acc.KeyOrg != "") {
		return "", APIKey{}, errs.Refusedf("only a stackr admin can mint a key bound to no organization")
	} else if acc.KeyStack != "" {
		return "", APIKey{}, errs.Refusedf("a stack key cannot mint keys")
	} else if acc.KeyCapped {
		if l, ok := authz.ParseLevel(level); !ok || l > acc.KeyLevel {
			return "", APIKey{}, errs.Refusedf("a key cannot mint above its own level")
		}
	}
	return o.mintKey(ctx, by.User.ID, by.KeyID, orgID, name, level, stack, expires)
}

// mintKey is the one place a key is made (the CLI browser exchange too); keyID
// is the key behind the request, "" for a session or an exchange. The key row
// and its audit event commit together.
func (o *Orchestrator) mintKey(ctx context.Context, userID, keyID, orgID, name, level, stack string, expires *time.Time) (string, APIKey, error) {
	u, err := o.users.Get(ctx, userID)
	if err != nil {
		return "", APIKey{}, err
	}
	role := ""
	if orgID != "" {
		roles, err := o.orgs.Roles(ctx, userID)
		if err != nil {
			return "", APIKey{}, err
		}
		if role = roles[orgID]; role == "" {
			return "", APIKey{}, errs.ErrNotFound
		}
	}
	stackID := ""
	if stack != "" {
		if orgID == "" {
			return "", APIKey{}, errs.Invalidf("stack", "a stack key needs an organization")
		}
		st, err := o.stacks.GetBySlug(ctx, orgID, stack)
		if errors.Is(err, errs.ErrNotFound) {
			return "", APIKey{}, errs.Invalidf("stack", "no stack %q in this organization", stack)
		}
		if err != nil {
			return "", APIKey{}, err
		}
		stackID = st.ID
	}
	var tok string
	var k APIKey
	err = o.store.Tx(ctx, func(tx store.Tx) (err error) {
		if tok, k, err = user.New(tx.Users, tx.Sessions, tx.APIKeys).MintKeyUntil(ctx, u, orgID, role, name, level, stackID, expires); err != nil {
			return err
		}
		return audit(tx).Append(ctx, securitylog.Event{
			Action: securitylog.KeyMint, ActorID: userID, KeyID: keyID, TargetKind: "api_key", TargetID: k.ID,
			Detail: fmt.Sprintf("name=%s org=%s level=%s stack=%s", k.Name, orgID, level, stackID),
		})
	})
	if err != nil {
		return "", APIKey{}, err
	}
	k.Stack = stack
	return tok, k, nil
}

// Keys lists the user's keys; Stack is the slug of the stack a key is limited to.
func (o *Orchestrator) Keys(ctx context.Context, userID string) ([]APIKey, error) {
	ks, err := o.users.Keys(ctx, userID)
	for i := range ks {
		if ks[i].StackID == nil {
			continue
		}
		if st, err := o.stacks.Get(ctx, *ks[i].StackID); err == nil {
			ks[i].Stack = st.Slug
		}
	}
	return ks, err
}

// RotateKey gives one of the caller's keys a new secret, shown once: the id,
// scope, level and expiry stay, the old secret stops working. A capped or
// stack key may rotate only itself.
func (o *Orchestrator) RotateKey(ctx context.Context, by *Principal, keyID string) (string, APIKey, error) {
	if (by.Access.KeyCapped || by.Access.KeyStack != "" || by.Access.KeyOrg != "") && keyID != by.KeyID {
		return "", APIKey{}, errs.Refusedf("a limited key can rotate only itself")
	}
	var tok string
	var k APIKey
	err := o.store.Tx(ctx, func(tx store.Tx) (err error) {
		if tok, k, err = user.New(tx.Users, tx.Sessions, tx.APIKeys).RotateKey(ctx, by.User.ID, keyID); err != nil {
			return err
		}
		return audit(tx).Append(ctx, securitylog.Event{
			Action: securitylog.KeyRotate, ActorID: by.User.ID, KeyID: by.KeyID, TargetKind: "api_key", TargetID: keyID,
		})
	})
	if err != nil {
		return "", APIKey{}, err
	}
	o.accessChanged(by.User.ID)
	return tok, k, o.fillKeyStacks(ctx, []APIKey{k})
}

// OrgKeys lists every key bound to the org, whoever minted it: an org owner
// sees and can revoke them. AllKeys lists every key on the server (admin).
func (o *Orchestrator) OrgKeys(ctx context.Context, orgID string) ([]APIKey, error) {
	ks, err := user.New(o.store.Users, o.store.Sessions, o.store.APIKeys).OrgKeys(ctx, orgID)
	if err != nil {
		return nil, err
	}
	return ks, o.fillKeyStacks(ctx, ks)
}

func (o *Orchestrator) AllKeys(ctx context.Context) ([]APIKey, error) {
	ks, err := user.New(o.store.Users, o.store.Sessions, o.store.APIKeys).AllKeys(ctx)
	if err != nil {
		return nil, err
	}
	return ks, o.fillKeyStacks(ctx, ks)
}

func (o *Orchestrator) fillKeyStacks(ctx context.Context, ks []APIKey) error {
	for i := range ks {
		if ks[i].StackID == nil {
			continue
		}
		if st, err := o.stacks.Get(ctx, *ks[i].StackID); err == nil {
			ks[i].Stack = st.Slug
		}
	}
	return nil
}

// RevokeOrgKey deletes a key bound to the org, whoever owns it; a key of
// another org is not found. orgID "" is the admin's: any key.
func (o *Orchestrator) RevokeOrgKey(ctx context.Context, by *Principal, orgID, keyID string) error {
	// an org-bound key manages its own org's keys, never another org's or the admin's list
	if a := by.Access; (a.KeyCapped || a.KeyStack != "" || (a.KeyOrg != "" && orgID != a.KeyOrg)) && keyID != by.KeyID {
		return errs.Refusedf("a limited key can revoke only itself")
	}
	var owner string
	err := o.store.Tx(ctx, func(tx store.Tx) error {
		l := user.New(tx.Users, tx.Sessions, tx.APIKeys)
		k, err := l.KeyOf(ctx, keyID)
		if err != nil {
			return err
		}
		if orgID != "" && (k.OrgID == nil || *k.OrgID != orgID) {
			return errs.ErrNotFound
		}
		if err := l.DeleteKey(ctx, keyID); err != nil {
			return err
		}
		owner = k.UserID
		return audit(tx).Append(ctx, securitylog.Event{
			Action: securitylog.KeyRevoke, ActorID: by.User.ID, KeyID: by.KeyID, TargetKind: "api_key", TargetID: keyID,
			Detail: "owner=" + k.UserID,
		})
	})
	if err != nil {
		return err
	}
	o.accessChanged(owner)
	return nil
}

// RevokeKey deletes one of the caller's keys; a capped or stack key may
// revoke only itself.
func (o *Orchestrator) RevokeKey(ctx context.Context, by *Principal, keyID string) error {
	if (by.Access.KeyCapped || by.Access.KeyStack != "" || by.Access.KeyOrg != "") && keyID != by.KeyID {
		return errs.Refusedf("a limited key can revoke only itself")
	}
	err := o.store.Tx(ctx, func(tx store.Tx) error {
		if err := user.New(tx.Users, tx.Sessions, tx.APIKeys).RevokeKey(ctx, by.User.ID, keyID); err != nil {
			return err
		}
		return audit(tx).Append(ctx, securitylog.Event{
			Action: securitylog.KeyRevoke, ActorID: by.User.ID, KeyID: by.KeyID, TargetKind: "api_key", TargetID: keyID,
		})
	})
	if err != nil {
		return err
	}
	o.accessChanged(by.User.ID)
	return nil
}

// ---- settings: the one catalogue ----

// Settings is the catalogue every surface enumerates.
func (o *Orchestrator) Settings() []Knob { return settings.Catalogue }

// Setting is a flat knob's effective value; the alert webhook's and the
// heartbeat's are masked as the Alerts tab shows them.
func (o *Orchestrator) Setting(ctx context.Context, key string) (string, error) {
	v, err := o.settings.Get(ctx, key)
	if key == alertURLKey || key == heartbeatKey {
		v = settings.MaskURL(v)
	}
	return v, err
}

// scheduleKnobs are the settings the cron table is built from.
var scheduleKnobs = map[string]bool{
	"panel_backup_enabled":      true,
	"panel_backup_schedule":     true,
	"cleanup_schedule":          true,
	"cleanup_enabled":           true,
	"orphans_enabled":           true,
	"orphans_schedule":          true,
	"registry_cleanup_schedule": true,
}

// SetSetting writes one flat knob; see SetSettings. The server file's binding
// (server_config_*) is bind's: it checks the connector, this would not.
func (o *Orchestrator) SetSetting(ctx context.Context, key, raw string, confirm ...string) error {
	if slices.ContainsFunc(settings.Catalogue, func(k Knob) bool { return k.Key == key && k.ConfigOnly }) {
		return errs.Invalidf(key, "%s is set by binding the server file (PUT /admin/config-repo)", key)
	}
	return o.SetSettings(ctx, map[string]string{key: raw}, confirm...)
}

// SetSettings writes flat knobs as one save: every value is checked before
// any is written (a typo is refused, B24), the schedule reloads once if a
// schedule knob changed, and the proxy is re-pushed once, since several flat
// knobs live in its config; workers and the watch interval are re-read live.
// Saves run one at a time: the proxy_custom take-back must not undo another
// save's value. The write order is fixed: root_domain (it renames the hosts
// the panel is checked against), panel_domain, the rest, proxy_custom last (so
// a failed write before it leaves nothing for the take-back).
func (o *Orchestrator) SetSettings(ctx context.Context, vals map[string]string, confirm ...string) error {
	// ponytail: one process-wide save lock, in the repo lock map; per-key locks if saves ever contend.
	m, _ := o.repoLocks.LoadOrStore("settings", &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	// Serialize enabling tailnet-only access with connector install changes,
	// including the removal transaction's final access-mode check.
	if vals["panel_tailscale"] == "true" {
		defer o.xinst.lock(nil)()
	}
	vals = maps.Clone(vals)
	// every refused field at once, in key order; anything else stops the save
	var bad []error
	for _, key := range slices.Sorted(maps.Keys(vals)) {
		if err := o.checkSetting(ctx, vals, key); err != nil {
			if _, ok := errs.IsInvalid(err); !ok {
				return err
			}
			bad = append(bad, err)
		}
	}
	if len(bad) > 0 {
		return errors.Join(bad...)
	}
	if root, rename := vals["root_domain"]; rename {
		if panel, ok := vals["panel_domain"]; ok {
			if err := o.checkPanelAgainstRename(ctx, root, o.panelDomainAfter(panel)); err != nil {
				return err
			}
		}
	}
	_, custom := vals["proxy_custom"]
	was, _ := o.settings.Get(ctx, "proxy_custom")
	panelWas, _ := o.settings.Get(ctx, "panel_domain")
	addrWas, _ := o.settings.Get(ctx, "panel_address")
	reload := false
	rank := func(k string) int {
		switch k {
		case "root_domain":
			return 0
		case "panel_domain":
			return 1
		case "proxy_custom":
			return 3
		}
		return 2
	}
	keys := slices.SortedFunc(maps.Keys(vals), func(a, b string) int { return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(a, b)) })
	for _, key := range keys {
		raw := vals[key]
		write := func() error { return o.settings.Set(ctx, key, raw) }
		if key == "root_domain" {
			write = func() error { return o.setRootDomain(ctx, raw, strings.Join(confirm, "")) } // renames the instance domain resource
		}
		if key == "node_shell" {
			write = func() error { return o.setNodeShell(ctx, raw) }
		}
		if err := write(); err != nil {
			return err
		}
		reload = reload || scheduleKnobs[key]
	}
	if reload {
		o.sched.Reload(ctx)
	}
	if slices.ContainsFunc(keys, func(k string) bool { return strings.HasPrefix(k, "observe_") }) {
		if k, err := o.observeKnobs(ctx); err == nil {
			o.observe.on.Store(k.on)
		}
		o.startSyncObserve() // a first pull takes a while; the tab shows how it went
	}
	err := o.sync.Sync(ctx)
	if a, ok := vals["panel_address"]; ok && a != addrWas {
		o.dnsKick.Kick() // the panel's record follows at once
	}
	if p, ok := vals["panel_domain"]; ok && p != panelWas {
		// connectors keep the webhook URL they were made with; a failure is
		// logged per App and does not fail the save. Runs even after a failed
		// push: the row is written, and a re-save of it would not get here.
		_ = o.SyncConnectorHooks(ctx)
	}
	if err != nil && custom {
		// Caddy checks proxy_custom only at the push, after the row is
		// written; a value it cannot load would fail every later push, so
		// take it back.
		// ponytail: restored even when the push failed for another reason.
		if rerr := o.settings.Set(ctx, "proxy_custom", was); rerr != nil {
			return errors.Join(err, rerr)
		}
		return errors.Join(err, o.sync.Sync(ctx))
	}
	return err
}

// serverFileKey marks a save the server file's apply made, so the log says so.
type serverFileKey struct{}

func withServerFile(ctx context.Context) context.Context {
	return context.WithValue(ctx, serverFileKey{}, true)
}

// nodeShellOn is the switch's meaning: only "true" is on, anything else is off.
func nodeShellOn(v string) bool { return v == "true" }

// setNodeShell writes the node shell switch and, only when its value really
// changes, one log row. Turning it on writes the row in the same transaction,
// so it never switches on unlogged. Turning it off must still work, so a row
// that cannot be written is logged and the switch goes off anyway.
func (o *Orchestrator) setNodeShell(ctx context.Context, raw string) error {
	db := o.shellLive.timing().db
	ctx, cancel := context.WithTimeout(ctx, db)
	defer cancel()
	was, err := o.settings.Get(ctx, "node_shell")
	if err != nil {
		return err
	}
	// stored as true or false only, so every reader sees the same two values
	on := nodeShellOn(raw)
	stored := strconv.FormatBool(on)
	if on == nodeShellOn(was) {
		return o.settings.Set(ctx, "node_shell", stored)
	}
	word, from := "off", "panel"
	if on {
		word = "on"
	}
	if ctx.Value(serverFileKey{}) != nil {
		from = "server file"
	}
	user, key := store.ActorFrom(ctx)
	meta := metaFrom(ctx)
	row := securitylog.Event{
		Action: securitylog.NodeShellSetting, ActorID: user, KeyID: key,
		TargetKind: ScopeServer, TargetID: ScopeServer, Detail: word + ", " + from,
		IP: meta.IP, UserAgent: meta.agent(),
	}
	if !on {
		if err := o.settings.Set(ctx, "node_shell", stored); err != nil {
			return err
		}
		// the switch is off: a hang up now must not lose its row
		rctx, stop := context.WithTimeout(context.WithoutCancel(ctx), db)
		defer stop()
		if err := securitylog.New(o.store.SecurityEvents).Append(rctx, row); err != nil {
			slog.Error("audit", "action", row.Action, "error", err.Error())
		}
		return nil
	}
	return o.store.Tx(ctx, func(tx store.Tx) error {
		if err := audit(tx).Append(ctx, row); err != nil {
			return err
		}
		return tx.Settings.Set(ctx, "node_shell", stored)
	})
}

// checkSetting is one key's refusal; a panel domain is stored cleaned.
func (o *Orchestrator) checkSetting(ctx context.Context, vals map[string]string, key string) error {
	raw := vals[key]
	if err := settings.Check(key, raw); err != nil {
		return err
	}
	if key == "acme_email" || key == "alert_webhook_url" {
		// what the server file's Parse refuses, so export then plan reads clean
		if _, err := serverconfig.CheckSetting(key, raw); err != nil {
			if key == "alert_webhook_url" {
				return errs.Invalidf(key, "Give an http or https URL.")
			}
			return errs.Invalidf(key, "%s.", strings.TrimSuffix(err.Error(), ".")) // it starts with the value
		}
	}
	// The masked form reads back as a valid URL; saving it would drop the
	// real webhook.
	if key == "alert_webhook_url" && strings.HasSuffix(raw, "/…") {
		return errs.Invalidf(key, "That is the masked URL. Paste the full webhook URL.")
	}
	if key == "trusted_proxies" {
		for _, r := range splitList(raw) {
			if strings.EqualFold(r, domain.CloudflareKeyword) {
				continue
			}
			if _, err := netip.ParsePrefix(r); err != nil {
				if _, err := netip.ParseAddr(r); err != nil {
					return errs.Invalidf("trusted_proxies", "%q is not an IP, a CIDR or cloudflare.", r)
				}
			}
		}
	}
	if key == "trusted_proxies" || key == "sites_through" {
		if err := o.checkThrough(ctx, vals, key); err != nil {
			return err
		}
	}
	if key == "panel_tailscale" {
		if err := o.checkPanelAccess(ctx, vals); err != nil {
			return err
		}
	}
	if key == "panel_domain" {
		host, err := o.cleanPanelDomain(ctx, raw)
		if err != nil {
			return err
		}
		vals[key] = host
		effective := o.panelDomainAfter(host)
		private, err := o.panelTailnetOnly(ctx)
		if err != nil {
			return err
		}
		if private && !installspec.ValidPanelHostname(effective) {
			return errs.Invalidf(key, "Tailnet-only panel access needs a panel hostname.")
		}
		if err := o.checkPanelRoutes(ctx, effective); err != nil {
			return err
		}
		if err := o.checkPanelResolves(ctx, effective); err != nil {
			return err
		}
	}
	if key == "panel_address" {
		_, _, vals[key], _ = settings.ParsePanelAddress(raw)
	}
	if key == "root_domain" {
		if err := o.checkRootDomain(ctx, raw); err != nil {
			return err
		}
	}
	if key == "node_shell" {
		return o.checkNodeShellOn(ctx, raw)
	}
	return nil
}

// checkThrough refuses sites_through=proxy with no trusted proxies, on the
// values as the save leaves them: every site would answer 403 to everyone.
func (o *Orchestrator) checkThrough(ctx context.Context, vals map[string]string, key string) error {
	after := func(k string) string {
		if v, ok := vals[k]; ok {
			return strings.TrimSpace(v)
		}
		v, _ := o.settings.Get(ctx, k)
		return v
	}
	if after("sites_through") == domain.ThroughProxy && len(splitList(after("trusted_proxies"))) == 0 {
		if key == "sites_through" {
			return errs.Invalidf(key, "Trusted proxies are empty. Add them before choosing proxy.")
		}
		return errs.Invalidf(key, "Sites are set to be reached through the proxy, so trusted proxies cannot be empty.")
	}
	return nil
}

// panelDomainAfter is the effective panel hostname after saving a cleaned
// field. Clearing its row restores the installer value.
func (o *Orchestrator) panelDomainAfter(host string) string {
	return cmp.Or(host, o.cfg.PanelDomain)
}

// cleanPanelDomain is the host a panel_domain value stores: the form the
// proxy matches on, so a pasted URL, a host:port or a trailing dot cannot
// lock the panel out. A wildcard, localhost and an address are refused. The
// value the setting already has passes as it is (a save that changes nothing
// must not fail), and "" clears it.
func (o *Orchestrator) cleanPanelDomain(ctx context.Context, raw string) (string, error) {
	if raw = strings.TrimSpace(raw); raw == "" {
		return "", nil
	}
	if cur, _ := o.settings.Get(ctx, "panel_domain"); cur == raw {
		return raw, nil
	}
	host, err := installspec.CheckRoot(raw)
	if err != nil {
		return "", errs.Invalidf("panel_domain", "%s", err.Error())
	}
	if strings.HasPrefix(host, "*.") {
		return "", errs.Invalidf("panel_domain", "The panel needs one host, not a wildcard.")
	}
	return host, nil
}

// checkPanelAgainstRename refuses a panel_domain that a root_domain moved in
// the same save would turn into a tile's host: the panel vhost sorts first,
// so the tile would be dead.
func (o *Orchestrator) checkPanelAgainstRename(ctx context.Context, rawRoot, panel string) error {
	old, err := o.settings.Get(ctx, "root_domain")
	if err != nil {
		return err
	}
	oldBare, bare := strings.TrimPrefix(old, "*."), strings.TrimPrefix(installspec.CleanHost(rawRoot), "*.")
	if rawRoot == "" || bare == oldBare {
		return nil
	}
	inst, ok, err := o.instanceRow(ctx, oldBare)
	if err != nil || !ok {
		return err
	}
	p, err := o.planRename(ctx, inst, bare)
	if err != nil {
		return err
	}
	if slices.Contains(p.to, panel) || slices.Contains(p.rowTo, panel) {
		return errs.Conflictf("%s would be a tile domain after the root moves: the panel would shadow it.", panel)
	}
	return nil
}

// SettingDefaults is the server rung of the cascade.
func (o *Orchestrator) SettingDefaults(ctx context.Context) (settings.Settings, error) {
	return o.settings.Defaults(ctx)
}

// SetSettingDefaults merges into the server rung; every running tile
// redeploys (B34) and the proxy is re-pushed (protect). A change to internet
// alone redeploys only the tiles whose effective value moved.
func (o *Orchestrator) SetSettingDefaults(ctx context.Context, vals map[string]string) error {
	cur, err := o.settings.Defaults(ctx)
	if err != nil {
		return err
	}
	var protectErr error
	var merged string
	if next, err := settings.Merge(cur, vals, settings.Server); err == nil { // a refused merge is SetDefaults' to say
		protectErr = checkProtect(nil, cur.JSON(), next.JSON())
		merged = next.JSON()
	}
	if err := errors.Join(o.checkValLimits(ctx, vals), protectErr); err != nil {
		return err
	}
	orgs, err := o.orgs.ListAll(ctx)
	if err != nil {
		return err
	}
	var all []Tile
	for _, og := range orgs {
		ts, err := o.scopeTiles(ctx, ParamScope{Kind: "org", ID: og.ID})
		if err != nil {
			return err
		}
		all = append(all, ts...)
	}
	if merged != "" && setsNone(cur.JSON(), merged) {
		if err := o.checkClosable(ctx, all); err != nil {
			return err
		}
	}
	before, err := o.closedMap(ctx, all)
	if err != nil {
		return err
	}
	if err := o.settings.SetDefaults(ctx, vals); err != nil {
		return err
	}
	next, nerr := o.settings.Defaults(ctx)
	if nerr == nil && opensInternet(cur.JSON(), next.JSON()) {
		if err := o.grantWidened(ctx, hostgrant.InternetOpen, all...); err != nil {
			return err
		}
	}
	if nerr == nil && internetOnly(cur.JSON(), next.JSON()) {
		return o.afterRungSave(ctx, cur.JSON(), next.JSON(), all, before, nil)
	}
	for _, og := range orgs {
		if err := o.redeployScope(ctx, ParamScope{Kind: "org", ID: og.ID}); err != nil {
			return err
		}
	}
	return o.sync.Sync(ctx)
}

// ---- self-upgrade ----

// Version is the running build.
func (o *Orchestrator) Version() string { return o.cfg.Version }

// keyUpgradeLatest is the release the last update check found (a settings
// row, not a knob): the Update tab shows it after a restart.
const keyUpgradeLatest = "upgrade_latest"

// keyUpgradeChecked is when the last check completed (RFC 3339), manual or
// automatic: the interval counts from it across restarts.
const keyUpgradeChecked = "upgrade_checked_at"

// keyUpgradeBuild is the build that made the last check: an answer older
// than the running build is stale only when another build asked.
const keyUpgradeBuild = "upgrade_checked_build"

// CheckUpgrade asks the release host for the latest release and remembers it; newer
// says whether it is newer than this build (false on a dev build).
func (o *Orchestrator) CheckUpgrade(ctx context.Context) (latest string, newer bool, err error) {
	o.upgradeCheckMu.Lock() // one check at a time: answers land in the order they were asked
	defer o.upgradeCheckMu.Unlock()
	o.upgradeTried.Store(time.Now().UnixNano()) // cleared below once an answer is stored
	if latest, err = o.upgrade.Check(ctx); err != nil {
		return "", false, err
	}
	if latest == "" && o.upgrade.Upgradable() {
		// a release whose digest is not uploaded yet: nothing learned, so the
		// last answer and its time stay and the retry comes soon
		return "", false, nil
	}
	if err := o.store.Settings.Set(ctx, keyUpgradeLatest, latest); err != nil {
		slog.Warn("update check: not remembered", "err", err)
	}
	_ = o.store.Settings.Set(ctx, keyUpgradeBuild, o.upgrade.Version)
	if o.upgrade.Upgradable() {
		if err := o.store.Settings.Set(ctx, keyUpgradeChecked, time.Now().UTC().Format(time.RFC3339)); err != nil {
			slog.Warn("update check: time not remembered", "err", err)
		}
	}
	o.upgradeTried.Store(0)
	_, newer = o.upgrade.Available(latest)
	return latest, newer, nil
}

// LastUpgradeCheck is the last check's answer, compared with this build;
// ok is false when none ran. A dev build needs none: its answer is "".
func (o *Orchestrator) LastUpgradeCheck(ctx context.Context) (latest string, newer, ok bool) {
	if !o.upgrade.Upgradable() {
		return "", false, true
	}
	latest, ok, _ = o.store.Settings.Get(ctx, keyUpgradeLatest)
	// A build ahead of the latest release (a dev build) is not stale: it asked itself.
	if by, _, _ := o.store.Settings.Get(ctx, keyUpgradeBuild); ok && by != o.upgrade.Version && upgrade.Newer(o.upgrade.Version, latest) {
		return "", false, false // checked before this build was installed: stale
	}
	_, newer = o.upgrade.Available(latest)
	return latest, newer, ok
}

// UpgradeCheckedAt is when the last check completed; zero = never.
func (o *Orchestrator) UpgradeCheckedAt(ctx context.Context) time.Time {
	v, _, _ := o.store.Settings.Get(ctx, keyUpgradeChecked)
	at, _ := time.Parse(time.RFC3339, v)
	return at
}

// UpgradeCheckedText is the Update tab's "Checked 5 min ago" line.
func (o *Orchestrator) UpgradeCheckedText(ctx context.Context) string {
	at := o.UpgradeCheckedAt(ctx)
	if at.IsZero() {
		return "Never checked"
	}
	return "Checked " + ago(time.Since(at))
}

// SitesThroughChoices is the sites_through values, in the order a form shows them.
func SitesThroughChoices() []string { return settings.SitesThroughs }

// UpdateCheckChoices is the update_check values, in the order a form shows them.
func UpdateCheckChoices() []string { return settings.UpdateChecks }

// upgradeRetryEvery is how long a failed automatic check waits before the
// next try.
const upgradeRetryEvery = 15 * time.Minute

// autoUpgradeCheck refreshes upgrade_latest when the update_check interval
// has gone by since the last check, so the Update tab and the overview never
// sit on an old answer. It runs at boot and on the 30s tick; the interval
// counts from the stored time, so a restart does not reset it. A dev build
// has nothing to check; "off" never checks by itself.
func (o *Orchestrator) autoUpgradeCheck(ctx context.Context) {
	if !o.upgrade.Upgradable() || !o.upgradeChecking.CompareAndSwap(false, true) {
		return
	}
	defer o.upgradeChecking.Store(false)
	raw, _ := o.settings.Get(ctx, "update_check")
	every, ok := settings.UpdateCheckEvery(raw)
	if !ok || every == 0 {
		return
	}
	if at := o.UpgradeCheckedAt(ctx); !at.IsZero() && time.Since(at) < every {
		return
	}
	// a failed check is not retried on every tick: the release host is asked
	// again after upgradeRetryEvery at the soonest
	if t := o.upgradeTried.Load(); t != 0 && time.Since(time.Unix(0, t)) < min(every, upgradeRetryEvery) {
		return
	}
	if _, _, err := o.CheckUpgrade(ctx); err != nil {
		slog.Warn("update check: automatic", "err", err)
	}
}

// Upgrade queues the self-upgrade to tag: pull, pre-upgrade archive, then
// the helper container swaps the panel.
func (o *Orchestrator) Upgrade(ctx context.Context, tag string) (Job, error) {
	if !o.upgrade.Upgradable() {
		return Job{}, errs.Conflictf("A dev build cannot update itself. Run stackr-install from the release to move this box onto it.")
	}
	// Refused, not superseded: a running upgrade cannot be stopped (its flow
	// outlives the request), so a second one would only fail at its launch
	// after moving the worker rollout target.
	upgradeEnqueue.Lock()
	defer upgradeEnqueue.Unlock()
	if o.UpgradeUnderway(ctx) {
		return Job{}, errs.Conflictf("An update is already underway.")
	}
	if o.movePanelLive(ctx) {
		return Job{}, errs.Conflictf("The panel database is moving. Update when it is done.")
	}
	// The new panel rolls the workers onto its build once it has published
	// its image (rolloutAfterBoot); a stop from an earlier rollout is over.
	if err := errors.Join(o.store.Settings.Delete(ctx, keyRolloutStopped), o.store.Settings.Delete(ctx, keyUpgradeFailure)); err != nil {
		return Job{}, err
	}
	if err := o.setRolloutTarget(ctx, tag); err != nil {
		return Job{}, err
	}
	return o.enqueue(ctx, kindUpgrade, upgradeJob{Tag: tag}, job.All)
}

// upgradeEnqueue makes Upgrade's check and enqueue one step (a double click).
// ponytail: one controller process, so a process lock is enough.
var upgradeEnqueue sync.Mutex

// UpgradeHeld: an upgrade helper runs on the controller. It runs from the
// old panel's launch through the new panel's trial, then exits: on a pass
// the new panel stays, on a fail the old one is back. Meanwhile the job
// queue starts nothing (jobs.Options.Hold), since the old panel's jobs die
// with it and a rollback restores the database under the new panel's jobs,
// and the panel and API refuse changes for the same reason. A flag, never a
// Docker call: set when this panel launches the helper or finds one running
// at boot, cleared when it exits (watchUpgrader).
func (o *Orchestrator) UpgradeHeld() bool { return o.upgrading.Load() }

// How long a hold lasts at most, and how often watchUpgrader asks again
// after a Docker error. The helper's gate is bounded by panel.Leaf.Deadline.
var upgradeHoldCap, upgradeRetry = 15 * time.Minute, 2 * time.Second

// runningUpgrader is the upgrade helper running on the controller; "" = none.
func (o *Orchestrator) runningUpgrader(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cs, err := o.docker.List(ctx, map[string]string{installspec.LabelRole: "upgrader"})
	if err != nil {
		return "", err
	}
	if i := slices.IndexFunc(cs, func(c docker.Container) bool { return c.State == "running" }); i >= 0 {
		return cs[i].ID, nil
	}
	return "", nil
}

// bootUpgradeHold is the boot's one Docker check: a helper running means
// this panel is on trial (or back after a rollback), so it holds until the
// helper exits. A Docker error holds too, and watchUpgrader asks again: a
// change let through mid-trial could be lost. No controller row: no helper.
func (o *Orchestrator) bootUpgradeHold(ctx context.Context) {
	cctx, err := o.withController(ctx)
	if err != nil {
		return
	}
	if id, err := o.runningUpgrader(cctx); err == nil && id == "" {
		return
	}
	o.holdUpgrade()
}

// holdUpgrade sets the hold and watches the helper until it exits.
func (o *Orchestrator) holdUpgrade() {
	o.upgrading.Store(true)
	o.detach(context.Background(), o.watchUpgrader)
}

// watchUpgrader waits on the running helper and clears the hold once none
// runs. A Docker error keeps the hold and asks again; after upgradeHoldCap
// the hold ends anyway, with a warning, so a stuck helper never freezes the
// panel for good.
func (o *Orchestrator) watchUpgrader(ctx context.Context) {
	defer func() {
		o.upgrading.Store(false)
		o.upgradeStep.Store(0)
		if o.jobs != nil {
			o.jobs.Wake()
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, upgradeHoldCap)
	defer cancel()
	for {
		cctx, err := o.withController(ctx)
		id := ""
		if err == nil {
			id, err = o.runningUpgrader(cctx)
		}
		if err == nil && id == "" {
			o.settleMoveHelpers(cctx) // one that failed before the swap is never seen by the boot path otherwise
			return
		}
		if err == nil {
			if _, err = o.docker.Wait(cctx, id); err == nil {
				continue // exited: make sure no other one runs
			}
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				slog.Warn("upgrade: hold released without seeing the helper exit", "err", err)
			}
			return
		case <-time.After(upgradeRetry):
		}
	}
}

// upgradeLanded: j is an upgrade to the build running now. Its row was
// still running when the helper stopped the old panel; it succeeded.
func (o *Orchestrator) upgradeLanded(j store.Job) bool {
	var p upgradeJob
	return j.Kind == string(kindUpgrade) && json.Unmarshal([]byte(j.Payload), &p) == nil &&
		p.Tag != "" && strings.TrimPrefix(p.Tag, "v") == strings.TrimPrefix(o.cfg.Version, "v")
}

// UpgradeUnderway: an upgrade job is queued or running, or its helper is
// still swapping the panel. The Update tab keeps itself live through the
// restart on it, and offers no buttons.
func (o *Orchestrator) UpgradeUnderway(ctx context.Context) bool {
	if o.UpgradeHeld() {
		return true
	}
	js, err := o.store.Jobs.ListByState(ctx, "queued", "running")
	return err == nil && slices.ContainsFunc(js, func(j store.Job) bool { return j.Kind == string(kindUpgrade) })
}

// UpgradeWaits is the Update tab's line while the queued upgrade waits for
// running jobs; "" = none queued, or it starts on the next pass.
func (o *Orchestrator) UpgradeWaits(ctx context.Context) (string, error) {
	live, err := o.jobRows.List(ctx, job.Queued, job.Running)
	for _, j := range live {
		if j.Kind != string(kindUpgrade) || j.State != job.Queued {
			continue
		}
		if n := job.RunningAhead(j, live); n > 0 {
			return "Update waits for " + job.RunningJobs(n), err
		}
	}
	return "", err
}

// splitList reads a comma, space or newline separated setting.
func splitList(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' })
}

// TailscaleBound is whether a Tailscale install is bound; the panel_tailscale
// setting is only offered then (or while it is on, so it can be turned off).
func (o *Orchestrator) TailscaleBound(ctx context.Context) (bool, error) {
	if _, bound, err := o.tsBindingOf(ctx); err != nil || bound {
		return bound, err
	}
	on, err := o.settings.Get(ctx, "panel_tailscale")
	return on == "true", err
}

// panelTailnetOnly reads the admin's choice independently of connector state.
func (o *Orchestrator) panelTailnetOnly(ctx context.Context) (bool, error) {
	on, err := o.settings.Get(ctx, "panel_tailscale")
	return on == "true", err
}
