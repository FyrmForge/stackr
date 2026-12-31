package installspec

import "strings"

// TailscaleRepo is the Tailscale connector image, tagged like the panel's.
const TailscaleRepo = Repo + "-tailscale"

// TailscaleDigest is the pushed connector image's registry digest, stamped
// into stackrd at release build time with -ldflags. Empty on dev builds.
var TailscaleDigest string

// TailscaleImage is the connector image of a release, by tag.
func TailscaleImage(version string) string {
	return TailscaleRepo + ":" + strings.TrimPrefix(version, "v")
}

// TailscaleRef is the digest-pinned connector ref of a release, or "" when
// this build carries no digest.
func TailscaleRef(version string) string {
	if TailscaleDigest == "" {
		return ""
	}
	return TailscaleImage(version) + "@" + TailscaleDigest
}

// CatalogURL is where the built-in connector list is read from.
const CatalogURL = "https://raw.githubusercontent.com/FyrmForge/stackr-connectors/master/catalog.yml"
