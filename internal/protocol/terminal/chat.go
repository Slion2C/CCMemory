package terminal

// ChatInputFrame is a request/response RPC carried only on the authenticated,
// run-fenced Runner relay. ID correlates this connection's reply; InputID is the
// stable worker receipt key and survives HTTP/relay retries.
type ChatInputFrame struct {
	Type    string `json:"type"`
	ID      string `json:"id"`
	InputID string `json:"inputId,omitempty"`
	Kind    string `json:"kind,omitempty"`
	Text    string `json:"text,omitempty"`
	Status  int    `json:"status,omitempty"`
	Error   string `json:"error,omitempty"`
}

const FrameChatInput = "chat_input"
const FrameChatResult = "chat_result"
