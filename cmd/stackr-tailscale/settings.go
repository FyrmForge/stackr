package main

import (
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
)

const (
	modeTailscale = "tailscale"
	modeHeadscale = "headscale"
)

// Settings is what setup answers and stackr hands back sealed. The auth key is never in it.
type Settings struct {
	Mode          string `json:"mode"`
	OAuthClientID string `json:"oauth_client_id,omitempty"`
	OAuthSecret   string `json:"oauth_secret,omitempty"`
	Tag           string `json:"tag"`
	DeviceName    string `json:"device_name"`
	ControlURL    string `json:"control_url,omitempty"`
}

var (
	tagRe    = regexp.MustCompile(`^tag:[a-z][a-z0-9-]{0,62}$`)
	deviceRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

// identity is what a join depends on: a change needs a new join.
func (s Settings) identity() string {
	b, _ := json.Marshal([]string{s.Mode, s.OAuthClientID, s.Tag, s.DeviceName, s.ControlURL})
	return string(b)
}

func parseSettings(raw json.RawMessage) (Settings, bool) {
	var s Settings
	if len(raw) == 0 || string(raw) == "null" || json.Unmarshal(raw, &s) != nil || s.Mode == "" {
		return s, false
	}
	return s, true
}

// cleanControlURL is the bare https address of a control server (no path, query,
// fragment or userinfo), without a trailing slash.
func cleanControlURL(s string) (string, bool) {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Hostname() == "" || u.User != nil ||
		u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" || (u.Path != "" && u.Path != "/") ||
		strings.ContainsAny(s, " \t?#@") {
		return "", false
	}
	return "https://" + u.Host, true
}

// tagMsg is the one-line text shown when the control server refuses the tag.
func tagMsg(mode, tag string) string {
	if mode == modeHeadscale {
		return "Headscale did not accept this tag. Check tagOwners."
	}
	return tag + " is not in tagOwners, or your OAuth client was made without " + tag + ". Add the tag, then make a new OAuth client with it."
}
