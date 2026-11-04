package processjob

import "runtime"

// Supervisor names the OS boundary used for stop evidence.
func Supervisor() string {
	switch runtime.GOOS {
	case "windows":
		return "windows-job"
	case "linux":
		return "linux-pid-namespace"
	default:
		return ""
	}
}
