package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"
)

const (
	KindLegacy  = "legacy"
	KindAccess  = "access"
	KindBrowser = "browser"
)

// HashToken is the only form of a bearer token, pairing code or device token
// that is written to SQLite.
func HashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// AuthRecord is an active stored session. Stores must also validate the parent
// access token for child browser sessions on EVERY lookup, not just at login.
type AuthRecord struct {
	ID            string
	Label         string
	Kind          string
	ParentTokenID string
	Admin         bool
	AllowedRepos  []string
	CreatedAt     time.Time
	ExpiresAt     time.Time
}

// NewAuthSession never contains raw credentials. Kind and CreatedAt are required;
// missing kind is not implicitly promoted from legacy to a valid browser session.
// Child parent validation and insert must occur in one serialized transaction.
type NewAuthSession struct {
	ID            string
	TokenHash     string
	Label         string
	Kind          string
	ParentTokenID string
	Admin         bool
	AllowedRepos  []string
	CreatedAt     time.Time
	ExpiresAt     time.Time
}

// TokenMetadata is the only shape used by the administrative access-token list.
// It deliberately has no raw token, hash, browser session or parent credentials.
type TokenMetadata struct {
	ID           string     `json:"id"`
	Label        string     `json:"label"`
	AllowedRepos []string   `json:"allowedRepos"`
	CreatedAt    time.Time  `json:"createdAt"`
	ExpiresAt    time.Time  `json:"expiresAt"`
	RevokedAt    *time.Time `json:"revokedAt,omitempty"`
	Status       string     `json:"status"`
}

// IssuedAccessToken is returned only when creating an access token. HTTP may
// flatten Metadata into its one-time issuance response; lists never use this type.
type IssuedAccessToken struct {
	Token    string        `json:"token"`
	Metadata TokenMetadata `json:"metadata"`
}

type TokenPage struct {
	Tokens     []TokenMetadata `json:"tokens"`
	NextCursor string          `json:"nextCursor,omitempty"`
}

// Store contains persistence operations required by this capability. Revocation
// is persistent, and a parent revocation must invalidate all child sessions.
type Store interface {
	InsertAuthSession(ctx context.Context, in NewAuthSession) error
	FindAuthSession(ctx context.Context, tokenHash string, now time.Time) (AuthRecord, bool, error)
	// RevokeAuthSession is browser-only logout by hash, idempotent for unknowns.
	RevokeAuthSession(ctx context.Context, tokenHash string) error
	// Ordered DESC by (created_at,id). The core requests limit+1 for pagination.
	ListAuthAccessTokens(ctx context.Context, afterCreatedAt time.Time, afterID string, limit int) ([]TokenMetadata, error)
	// RevokeAuthAccessToken operates only on an access root's opaque ID.
	RevokeAuthAccessToken(ctx context.Context, id string, now time.Time) error
}
