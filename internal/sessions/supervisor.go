package sessions

import "agentrepo/internal/execution"

func ValidStopSupervisor(name string) bool { return execution.ValidStopSupervisor(name) }
