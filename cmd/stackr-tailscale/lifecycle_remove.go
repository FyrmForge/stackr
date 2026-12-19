package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
)

type removalAccount struct {
	ID       string          `json:"id"`
	Settings json.RawMessage `json:"settings"`
}

func (c *stackrClient) removalAccounts(ctx context.Context) ([]removalAccount, error) {
	var accounts []removalAccount
	var after string
	for {
		path := "/v1/removal/accounts"
		if after != "" {
			path += "?after=" + url.QueryEscape(after)
		}
		status, raw, err := c.do(ctx, http.MethodGet, path, nil)
		if err != nil || status != http.StatusOK {
			return nil, errors.New("the removal account grant could not be read")
		}
		var page struct {
			Accounts  []removalAccount `json:"accounts"`
			NextAfter string           `json:"next_after"`
		}
		if json.Unmarshal(raw, &page) != nil || len(accounts)+len(page.Accounts) > 1 {
			return nil, errors.New("the Tailscale install does not have exactly the reviewed account scope")
		}
		accounts = append(accounts, page.Accounts...)
		if page.NextAfter == "" {
			return accounts, nil
		}
		if page.NextAfter == after || len(page.Accounts) == 0 {
			return nil, errors.New("the removal account cursor did not advance")
		}
		after = page.NextAfter
	}
}

const (
	removeDNS        = "clear_dns"
	removeDevice     = "retire_device"
	removeFailed     = 2
	removeSkipped    = 3
	removeManual     = 4
	removeUnverified = 5
)

// removeLifecycle uses only the scoped account grant and this installation's
// storage. It never creates a replacement device or joins with fresh credentials.
func (r *Runtime) removeLifecycle(ctx context.Context, step string, accounts []removalAccount) int {
	if len(accounts) > 1 {
		return removeUnverified
	}
	keys, err := r.St.Keys(ctx, "device/")
	if err != nil {
		return removeFailed
	}
	ledgers, err := ledgerIDs(ctx, r.St)
	if err != nil {
		return removeFailed
	}
	if len(accounts) == 0 {
		state, err := r.St.Keys(ctx, statePrefix)
		if err != nil {
			return removeFailed
		}
		if len(keys) > 0 || len(ledgers) > 0 || len(state) > 0 {
			return removeUnverified
		}
		return removeSkipped
	}
	account := accounts[0]
	var saved struct {
		Settings json.RawMessage `json:"settings"`
	}
	if json.Unmarshal(account.Settings, &saved) != nil || account.ID == "" {
		return removeUnverified
	}
	s, ok := parseSettings(saved.Settings)
	if !ok {
		return removeUnverified
	}
	if s.Mode == modeHeadscale {
		// There is no verified API for removing a manually installed records
		// file or retiring its node. Ask for operator reconciliation.
		return removeManual
	}
	client := ledgerID(s.OAuthClientID)
	switch step {
	case removeDNS:
		for _, id := range ledgers {
			if id != client {
				return removeUnverified
			}
		}
		if len(ledgers) == 0 {
			return removeSkipped
		}
		tok, err := r.API.Token(ctx, s.OAuthClientID, s.OAuthSecret)
		if err != nil {
			return removeFailed
		}
		return cleanupVerifiedSplit(ctx, r.API, tok, ledger(r.St, s.OAuthClientID))
	case removeDevice:
		if len(ledgers) != 0 {
			return removeUnverified
		}
		if len(keys) == 0 {
			// A stored device state without a recorded identity is ambiguous.
			state, err := r.St.Keys(ctx, statePrefix)
			if err != nil {
				return removeFailed
			}
			if len(state) != 0 {
				return removeUnverified
			}
			return removeSkipped
		}
		return r.removeKnownDevices(ctx, s, keys)
	default:
		return removeUnverified
	}
}

func (r *Runtime) removeKnownDevices(ctx context.Context, s Settings, keys []string) int {
	client := ledgerID(s.OAuthClientID)
	var ids []string
	for _, key := range keys {
		record, found, err := loadJSON[deviceRec](ctx, r.St, key)
		if err != nil || !found || record.ID == "" || record.Mode != modeTailscale || record.Client != client {
			return removeUnverified
		}
		if !slices.Contains(ids, record.ID) {
			ids = append(ids, record.ID)
		}
	}
	tok, err := r.API.Token(ctx, s.OAuthClientID, s.OAuthSecret)
	if err != nil {
		return removeFailed
	}
	for _, id := range ids {
		if err := r.API.GetDevice(ctx, tok, id); err != nil {
			return removeManual
		}
	}
	for _, id := range ids {
		if err := r.API.DeleteDevice(ctx, tok, id); err != nil {
			var apiErr *APIError
			if errors.As(err, &apiErr) && apiErr.Status == http.StatusForbidden {
				return removeManual
			}
			// An authorization failure and a missing machine can both appear
			// as 404. Require reconciliation instead of assuming it is gone.
			return removeFailed
		}
	}
	return 0
}

// cleanupVerifiedSplit leaves a matching unfinished write for an operator to
// reconcile. A pending intent alone does not prove that we created a live entry.
func cleanupVerifiedSplit(ctx context.Context, api SplitAPI, token string, box Box) int {
	written, _, err := loadJSON[map[string][]string](ctx, box, keyWritten)
	if err != nil {
		return removeUnverified
	}
	pending, _, err := loadJSON[Pending](ctx, box, keyPending)
	if err != nil {
		return removeUnverified
	}
	live, err := api.GetSplit(ctx, token)
	if err != nil {
		return removeFailed
	}
	for host, wanted := range pending.Set {
		if cur, exists := live[host]; exists && eqSet(cur, wanted) && !eqSet(cur, written[host]) {
			return removeUnverified
		}
	}
	var remove []string
	for host, value := range written {
		if cur, exists := live[host]; exists && len(cur) != 0 && eqSet(cur, value) {
			remove = append(remove, host)
		}
	}
	slices.Sort(remove)
	if len(remove) != 0 {
		if err := api.PatchSplit(ctx, token, nil, remove); err != nil {
			return removeFailed
		}
	}
	if box.Delete(ctx, keyWritten) != nil || box.Delete(ctx, keyPending) != nil {
		return removeFailed
	}
	return 0
}
