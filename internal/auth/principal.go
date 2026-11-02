package auth

// AuthPrincipal is the browser session or scoped access token currently
// acting on a request. AllowedRepos is ["*"] or a list of sessions.project
// values.
type AuthPrincipal struct {
	ID            string   `json:"-"`
	Label         string   `json:"label,omitempty"`
	Admin         bool     `json:"admin"`
	AllowedRepos  []string `json:"allowedRepos"`
	Authenticated bool     `json:"authenticated"`
	// DeviceID is set only for a runner device token. Browser sessions leave
	// it empty.
	DeviceID string `json:"-"`
}
