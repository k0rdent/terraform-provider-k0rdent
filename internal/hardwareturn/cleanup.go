package hardwareturn

// CleanupBlocked reports whether a cluster or host group may still be taking
// servers. Missing and unrecognized states give no assurance that it is safe.
func CleanupBlocked(state string) bool {
	switch state {
	case "active", "failed", "deleting", "deleted":
		return false
	default:
		return true
	}
}
