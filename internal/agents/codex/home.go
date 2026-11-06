package codex

// NativeHomeFiles lists the login and configuration files a Runner may reuse
// from this device's Codex home. They never enter the content store.
func NativeHomeFiles() []string {
	return []string{"auth.json", "config.toml"}
}
