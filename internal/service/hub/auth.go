package hub

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"agentrepo/internal/model"
	"agentrepo/internal/repository/hubdb"
)

const (
	prefixSession = "ars_"
	// SessionTTL is how long a browser session or access token stays valid.
	SessionTTL = 30 * 24 * time.Hour
)

// ErrLoginFailed is returned for a wrong password and for an unknown token.
// The two cases share one error so a client cannot tell which factor was checked.
var ErrLoginFailed = errors.New("登录失败")

// ErrForbidden is the uniform denial for a repository the caller may not see,
// including a repository or session that does not exist.
var ErrForbidden = errors.New("无权访问该仓库")

// ErrNotAdmin means the caller is signed in but cannot manage tokens or devices.
var ErrNotAdmin = errors.New("需要管理员权限")

// Authenticator checks the admin password and browser or access tokens.
// A nil Authenticator means local mode, which does not ask for a login.
type Authenticator struct {
	store    *hubdb.Store
	password string
	now      func() time.Time
}

// NewAuthenticator binds login checks to the Hub database. An empty password
// disables password login; existing tokens still work.
func NewAuthenticator(store *hubdb.Store, password string) *Authenticator {
	return &Authenticator{store: store, password: password, now: time.Now}
}

// LoginPassword opens an administrator session when the password matches.
func (a *Authenticator) LoginPassword(ctx context.Context, password string) (string, model.AuthPrincipal, error) {
	if !passwordMatch(password, a.password) {
		return "", model.AuthPrincipal{}, ErrLoginFailed
	}
	return a.create(ctx, "管理员", true, []string{"*"})
}

// LoginToken opens a browser session with the same scope as an existing access
// token. The original token stays valid until it is revoked on its own.
func (a *Authenticator) LoginToken(ctx context.Context, token string) (string, model.AuthPrincipal, error) {
	record, ok, err := a.lookup(ctx, token)
	if err != nil {
		return "", model.AuthPrincipal{}, err
	}
	if !ok {
		return "", model.AuthPrincipal{}, ErrLoginFailed
	}
	return a.create(ctx, "浏览器", record.Admin, record.AllowedRepos)
}

// Authenticate resolves a raw session or access token. An empty or unknown
// token returns a zero principal and a nil error.
func (a *Authenticator) Authenticate(ctx context.Context, token string) (model.AuthPrincipal, error) {
	record, ok, err := a.lookup(ctx, token)
	if err != nil || !ok {
		return model.AuthPrincipal{}, err
	}
	return principalFrom(record), nil
}

// Logout revokes the presented session token.
func (a *Authenticator) Logout(ctx context.Context, token string) error {
	if !strings.HasPrefix(token, prefixSession) {
		return nil
	}
	return a.store.RevokeAuthSession(ctx, hubdb.HashToken(token))
}

// IssueToken creates a non-admin access token limited to repos.
func (a *Authenticator) IssueToken(ctx context.Context, label string, repos []string) (string, time.Time, []string, error) {
	normalized, err := NormalizeRepos(repos)
	if err != nil {
		return "", time.Time{}, nil, err
	}
	label = strings.TrimSpace(label)
	if label == "" {
		label = "访问令牌"
	}
	if utf8.RuneCountInString(label) > 80 {
		return "", time.Time{}, nil, errors.New("令牌名称过长")
	}
	raw, _, err := a.create(ctx, label, false, normalized)
	if err != nil {
		return "", time.Time{}, nil, err
	}
	return raw, a.now().Add(SessionTTL), normalized, nil
}

type principalContextKey struct{}

// WithPrincipal stores the authenticated caller on a request context.
func WithPrincipal(ctx context.Context, principal model.AuthPrincipal) context.Context {
	return context.WithValue(ctx, principalContextKey{}, principal)
}

// PrincipalFrom reads the caller stored by WithPrincipal.
func PrincipalFrom(ctx context.Context) (model.AuthPrincipal, bool) {
	principal, ok := ctx.Value(principalContextKey{}).(model.AuthPrincipal)
	return principal, ok
}

func (a *Authenticator) create(ctx context.Context, label string, admin bool, repos []string) (string, model.AuthPrincipal, error) {
	raw, hash, err := newPrefixedToken(prefixSession)
	if err != nil {
		return "", model.AuthPrincipal{}, err
	}
	id, err := newID()
	if err != nil {
		return "", model.AuthPrincipal{}, err
	}
	expires := a.now().Add(SessionTTL)
	if err := a.store.InsertAuthSession(ctx, hubdb.NewAuthSession{
		ID:           id,
		TokenHash:    hash,
		Label:        label,
		Admin:        admin,
		AllowedRepos: repos,
		ExpiresAt:    expires,
	}); err != nil {
		return "", model.AuthPrincipal{}, err
	}
	return raw, model.AuthPrincipal{
		ID:            id,
		Label:         label,
		Admin:         admin,
		AllowedRepos:  append([]string(nil), repos...),
		Authenticated: true,
	}, nil
}

func (a *Authenticator) lookup(ctx context.Context, token string) (hubdb.AuthRecord, bool, error) {
	if !strings.HasPrefix(token, prefixSession) || len(token) > 512 {
		return hubdb.AuthRecord{}, false, nil
	}
	return a.store.FindAuthSession(ctx, hubdb.HashToken(token), a.now())
}

func principalFrom(record hubdb.AuthRecord) model.AuthPrincipal {
	repos := append([]string(nil), record.AllowedRepos...)
	return model.AuthPrincipal{
		ID:            record.ID,
		Label:         record.Label,
		Admin:         record.Admin,
		AllowedRepos:  repos,
		Authenticated: true,
	}
}

// passwordMatch hashes both sides so the comparison length does not follow
// the submitted password. An empty configured password never matches.
func passwordMatch(got, want string) bool {
	if want == "" || got == "" {
		return false
	}
	sumGot := sha256.Sum256([]byte(got))
	sumWant := sha256.Sum256([]byte(want))
	return subtle.ConstantTimeCompare(sumGot[:], sumWant[:]) == 1
}

// NormalizeRepos checks an explicit repository grant. "*" must be the only entry.
func NormalizeRepos(repos []string) ([]string, error) {
	if len(repos) == 0 {
		return nil, errors.New("缺少仓库范围")
	}
	if len(repos) > 64 {
		return nil, errors.New("仓库范围过长")
	}
	seen := map[string]struct{}{}
	out := make([]string, 0, len(repos))
	for _, raw := range repos {
		item := strings.TrimSpace(raw)
		if item == "" || utf8.RuneCountInString(item) > 512 {
			return nil, errors.New("仓库名称无效")
		}
		if item == "*" {
			if len(repos) != 1 {
				return nil, errors.New("全量授权不能与其他仓库混用")
			}
			return []string{"*"}, nil
		}
		if _, ok := seen[item]; ok {
			continue
		}
		seen[item] = struct{}{}
		out = append(out, item)
	}
	if len(out) == 0 {
		return nil, errors.New("缺少仓库范围")
	}
	return out, nil
}

func newPrefixedToken(prefix string) (string, string, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", "", err
	}
	raw := prefix + base64.RawURLEncoding.EncodeToString(buf[:])
	return raw, hubdb.HashToken(raw), nil
}

func newID() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf[:]), nil
}
