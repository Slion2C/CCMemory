package auth

import "time"

// AuthPrincipal is the browser session or scoped access token currently acting
// on a request. AllowedRepos contains stable grants (or legacy-compatible grants
// from internal callers); HTTP issuance applies its stricter repository policy.
type AuthPrincipal struct {
	ID            string   `json:"-"`
	Label         string   `json:"label,omitempty"`
	Admin         bool     `json:"admin"`
	AllowedRepos  []string `json:"allowedRepos"`
	Authenticated bool     `json:"authenticated"`
	// ExpiresAt bounds the Cookie lifetime; parent expiry caps child expiry.
	ExpiresAt time.Time `json:"-"`
	Kind      string    `json:"-"`
	// DeviceID is set only for a runner device token. Browser sessions leave it empty.
	DeviceID string `json:"-"`
}
