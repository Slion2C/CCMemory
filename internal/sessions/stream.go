package sessions

import "context"

// StreamFrame is one server-sent event of a live transcript stream.
//
// Event is the SSE event name: "backlog" for the initial window, "append" for
// records written after it and "reset" when the native file was replaced or
// truncated (for example after /rewind). A reset makes the client discard its
// window and rebuild it from the frame, which is what keeps the terminal and
// the structured view showing the same conversation.
type StreamFrame struct {
	Event        string          `json:"-"`
	Messages     []SyncedMessage `json:"messages"`
	StartOffset  int64           `json:"startOffset,omitempty"`
	NextOffset   int64           `json:"nextOffset"`
	FileHeadHash string          `json:"fileHeadHash,omitempty"`
	HasOlder     bool            `json:"hasOlder"`
	TurnState    TurnState       `json:"turnState,omitempty"`
	// Reason explains a reset in text the UI can show.
	Reason string `json:"reason,omitempty"`
}

// SessionStream is one open live view of a native transcript. Next blocks until
// there is a frame, the wait budget expires or the context ends.
type SessionStream interface {
	// Next returns the next frame. ok is false when the wait budget expired
	// without new data, which lets the caller send a keepalive.
	Next(ctx context.Context) (frame StreamFrame, ok bool, err error)
	Close() error
}

// StreamOpener opens the live transcript stream for one session. The
// implementation lives with the transcript reader; transport only consumes it.
type StreamOpener interface {
	OpenStream(session Session, tailBytes int64) (SessionStream, error)
}
