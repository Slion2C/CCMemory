package sessions

import kernel "agentrepo/internal/kernel"

type Message = kernel.Message
type History = kernel.History
type SyncedMessage = kernel.SyncedMessage
type HistoryCursor = kernel.HistoryCursor
type SyncBoundary = kernel.SyncBoundary
type SyncState = kernel.SyncState
type HubEvent = kernel.HubEvent
type BlockKind = kernel.BlockKind
type DiffFileSummary = kernel.DiffFileSummary
type PlanStep = kernel.PlanStep
type QuestionItem = kernel.QuestionItem
type StructuredMeta = kernel.StructuredMeta

const (
	BlockText            = kernel.BlockText
	BlockToolCall        = kernel.BlockToolCall
	BlockToolResult      = kernel.BlockToolResult
	BlockPlan            = kernel.BlockPlan
	BlockQuestion        = kernel.BlockQuestion
	BlockApprovalRequest = kernel.BlockApprovalRequest
	BlockSystemNotice    = kernel.BlockSystemNotice
)

type TurnState string

const (
	TurnIdle             TurnState = "idle"
	TurnThinking         TurnState = "thinking"
	TurnRunningTool      TurnState = "running_tool"
	TurnAwaitingApproval TurnState = "awaiting_approval"
	TurnAwaitingInput    TurnState = "awaiting_input"
)

const (
	MaxHistoryBatchMessages = kernel.MaxHistoryBatchMessages
	MaxHistoryBodyBytes     = kernel.MaxHistoryBodyBytes
	MaxHistoryBatchBytes    = kernel.MaxHistoryBatchBytes
	MaxHistoryWarningCount  = kernel.MaxHistoryWarningCount
	MaxHistoryWarningBytes  = kernel.MaxHistoryWarningBytes
)
