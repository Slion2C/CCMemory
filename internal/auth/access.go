package auth

// FullAccess reports whether the grant is the whole directory.
func FullAccess(repos []string) bool {
	for _, repo := range repos {
		if repo == "*" {
			return true
		}
	}
	return false
}

// CanAccessRepo matches exact identities. Resolve legacy aliases against the
// complete session collection before using them for an authorization decision.
func CanAccessRepo(repos []string, identities ...string) bool {
	if FullAccess(repos) {
		return true
	}
	for _, repo := range repos {
		for _, identity := range identities {
			if identity != "" && repo == identity {
				return true
			}
		}
	}
	return false
}
