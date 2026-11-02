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

// CanAccessRepo reports whether project is inside the grant. A full grant
// allows every project, including one the caller is only probing for.
func CanAccessRepo(repos []string, project string) bool {
	if FullAccess(repos) {
		return true
	}
	for _, repo := range repos {
		if repo == project {
			return true
		}
	}
	return false
}
