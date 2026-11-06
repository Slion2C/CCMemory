package claude

// NativeHomeFiles lists the login and configuration files a Runner may reuse
// from this device's Claude home. They never enter the content store.
func NativeHomeFiles() []string {
	return []string{".credentials.json", "settings.json", "settings.local.json"}
}
