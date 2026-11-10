package sessions

import "agentrepo/internal/execution"

type RunClaim = execution.RunClaim
type RunView = execution.RunView
type StopBundleView = execution.StopBundleView
type HandoffView = execution.HandoffView
type ExecutionView = execution.ExecutionView
type ExecutionRequest = execution.ExecutionRequest
type ExecutionStore = execution.ExecutionStore
type Executions = execution.Executions

var ErrExecutionConflict = execution.ErrExecutionConflict
var ErrExecutionFenced = execution.ErrExecutionFenced
var ErrExecutionMissing = execution.ErrExecutionMissing
var NewExecutions = execution.NewExecutions

const (
	RunStarting = execution.RunStarting
	RunRunning  = execution.RunRunning
	RunStopping = execution.RunStopping
	RunUnknown  = execution.RunUnknown
	RunStopped  = execution.RunStopped
)
