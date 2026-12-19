package extmanifest

// Permission is one named right an installed connector may be granted.
type Permission struct {
	Name  string
	Words string // plain words for the install screen
	// Dangerous is flagged on the install screen.
	Dangerous bool
	// ServerOnly: only a server level install may ask for it.
	ServerOnly bool
}

// Permissions is every permission this stackr knows, in screen order.
var Permissions = []Permission{
	{Name: "addresses.read", Words: "Can see your addresses and which server serves each"},
	{Name: "private_dns.read", Words: "Can read declared records for the private names it serves", ServerOnly: true},
	{Name: "nodes.read", Words: "Can see your servers' names and tags"},
	{Name: "warnings.write", Words: "Can raise and clear its own warnings"},
}

// PermissionByName finds a permission in Permissions.
func PermissionByName(name string) (Permission, bool) {
	for _, p := range Permissions {
		if p.Name == name {
			return p, true
		}
	}
	return Permission{}, false
}

// Job is one thing a connector does for stackr.
type Job struct {
	Name  string
	Words string // plain words for the install screen
}

// Jobs is every job this stackr knows, in screen order.
var Jobs = []Job{
	{Name: "dns", Words: "Manages DNS records"},
	{Name: "tile_ingress", Words: "Offers ways to put a site on the internet"},
	{Name: "private_dns", Words: "Serves declared records for private names"},
	{Name: "panel_ui", Words: "Draws its own setup steps in the panel"},
}

func jobKnown(name string) bool {
	for _, j := range Jobs {
		if j.Name == name {
			return true
		}
	}
	return false
}
