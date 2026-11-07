package execution

// ValidStopSupervisor recognizes OS-enforced descendant boundaries. A
// process group or a user assertion cannot establish tree-zero evidence.
func ValidStopSupervisor(name string) bool {
	return name == "windows-job" || name == "linux-pid-namespace"
}
