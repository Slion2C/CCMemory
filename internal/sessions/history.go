package sessions

import kernel "agentrepo/internal/kernel"

type Message = kernel.Message
type History = kernel.History
type SyncedMessage = kernel.SyncedMessage
type HistoryCursor = kernel.HistoryCursor
type SyncBoundary = kernel.SyncBoundary
type SyncState = kernel.SyncState
type HubEvent = kernel.HubEvent

const (
	MaxHistoryBatchMessages = kernel.MaxHistoryBatchMessages
	MaxHistoryBodyBytes     = kernel.MaxHistoryBodyBytes
	MaxHistoryBatchBytes    = kernel.MaxHistoryBatchBytes
	MaxHistoryWarningCount  = kernel.MaxHistoryWarningCount
	MaxHistoryWarningBytes  = kernel.MaxHistoryWarningBytes
)
