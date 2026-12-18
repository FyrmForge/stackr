package placement

// Head is the Placement row's one line in Settings. At rest it is rest (the
// row's own summary); during a move it says so, the same words as the box.
func Head(rest, state, target string) string {
	switch state {
	case "back":
		return "moving back to " + target
	case "queued", "moving", "many":
		if target == "" {
			return "moving"
		}
		return "moving to " + target
	case "failed":
		return "move failed"
	case "cleaning":
		return "cleanup stopped"
	case "stuck", "stopped":
		return "move stopped"
	}
	return rest
}
