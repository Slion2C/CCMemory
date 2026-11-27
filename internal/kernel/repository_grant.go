package kernel

// RepoGrantFacts is the reduced evidence needed to resolve one repository grant
// without materializing the session directory. Identities use the same
// device-scoped forms as the snapshot authorization path, so a legacy display
// name or project path keeps the snapshot's uniqueness rule: a grant that names
// more than one identity authorizes nothing.
type RepoGrantFacts struct {
	// ExactKey reports that at least one visible session has RepoKey == grant.
	// A stable identity always takes priority over a legacy alias of the same
	// text.
	ExactKey bool
	// NameIdentities holds the distinct repository identities whose display
	// name is the grant.
	NameIdentities []string
	// ProjectIdentities holds the distinct device-scoped project identities whose
	// project path is the grant.
	ProjectIdentities []string
}
