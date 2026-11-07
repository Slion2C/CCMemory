package catalog

import (
	"agentrepo/internal/access"
	"agentrepo/internal/sessions"
)

type Session = sessions.Session
type Root = sessions.Root
type Source = sessions.Source
type Snapshot = sessions.Snapshot
type Store = sessions.Store
type HistoryReader = sessions.HistoryReader
type LegacyAnnotations = sessions.LegacyAnnotations
type RepositorySupport = sessions.RepositorySupport
type Annotation = sessions.Annotation
type Message = sessions.Message
type History = sessions.History
type SyncedMessage = sessions.SyncedMessage
type HistoryCursor = sessions.HistoryCursor
type SyncBoundary = sessions.SyncBoundary
type SyncState = sessions.SyncState
type HubEvent = sessions.HubEvent
type EventBroker = sessions.EventBroker
type Warning = sessions.Warning
type WarningKind = sessions.WarningKind
type WarningDetail = sessions.WarningDetail
type RepoWorkspace = sessions.RepoWorkspace
type RepositorySummary = sessions.RepositorySummary

const (
	MaxHistoryBatchMessages = sessions.MaxHistoryBatchMessages
	MaxHistoryBodyBytes     = sessions.MaxHistoryBodyBytes
	MaxHistoryBatchBytes    = sessions.MaxHistoryBatchBytes
	MaxHistoryWarningCount  = sessions.MaxHistoryWarningCount
	MaxHistoryWarningBytes  = sessions.MaxHistoryWarningBytes
)

const (
	Corrupt          = sessions.Corrupt
	Truncated        = sessions.Truncated
	Unsupported      = sessions.Unsupported
	Oversized        = sessions.Oversized
	InvalidID        = sessions.InvalidID
	UnsupportedAgent = sessions.UnsupportedAgent
)

type Aggregator = sessions.Aggregator

var ErrUnavailable = sessions.ErrUnavailable
var NewAggregator = sessions.NewAggregator
var NewCorruptWarning = sessions.NewCorruptWarning
var NewTruncatedWarning = sessions.NewTruncatedWarning
var NewUnsupportedWarning = sessions.NewUnsupportedWarning
var NewOversizedWarning = sessions.NewOversizedWarning
var NewInvalidIDWarning = sessions.NewInvalidIDWarning
var NewUnsupportedAgentWarning = sessions.NewUnsupportedAgentWarning
var ValidSessionID = sessions.ValidSessionID
var JsonProblemKind = sessions.JsonProblemKind
var ErrMetadataCorrupt = sessions.ErrMetadataCorrupt
var NewEventBroker = sessions.NewEventBroker

func ApplyAnnotation(s Session, a Annotation) Session { return sessions.ApplyAnnotation(s, a) }

func FilterSessions(items []Session, repos []string) []Session {
	return access.FilterSessions(items, repos)
}

func Decide(repos []string, item Session, ok bool, err error, visible ...[]Session) (Session, bool, error) {
	return access.Decide(repos, item, ok, err, visible...)
}
