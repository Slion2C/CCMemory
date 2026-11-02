package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"
)

// HashToken is the only form of a bearer token, pairing code or device token
// that is written to SQLite.
func HashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// AuthRecord is one stored browser session or scoped access token.
type AuthRecord struct {
	ID           string
	Label        string
	Admin        bool
	AllowedRepos []string
	ExpiresAt    time.Time
}

// NewAuthSession is the insert shape. TokenHash is hex(sha256(token)).
type NewAuthSession struct {
	ID           string
	TokenHash    string
	Label        string
	Admin        bool
	AllowedRepos []string
	ExpiresAt    time.Time
}

// Store contains only persistence operations required by this capability.
type Store interface {
	InsertAuthSession(ctx context.Context, in NewAuthSession) error
	FindAuthSession(ctx context.Context, tokenHash string, now time.Time) (AuthRecord, bool, error)
	RevokeAuthSession(ctx context.Context, tokenHash string) error
}
