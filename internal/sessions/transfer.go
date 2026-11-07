package sessions

import "agentrepo/internal/execution"

type TransferView = execution.TransferView
type TransferReport = execution.TransferReport

func CheckTransferWorkspace(w RepoWorkspace) error { return execution.CheckTransferWorkspace(w) }
