package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	prefixSession = "ars_"
	prefixAccess  = "art_"
	// SessionTTL is the maximum browser/access lifetime. Child sessions cannot
	// outlive the parent access token they were created from.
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

// ErrTokenNotFound covers unknown IDs and non-access rows uniformly.
var ErrTokenNotFound = errors.New("访问令牌不存在")

// ErrInvalidTokenPage is returned for malformed cursors or invalid page limits.
var ErrInvalidTokenPage = errors.New("访问令牌分页参数无效")

// Authenticator checks the admin password and browser or access tokens.
// A nil Authenticator means local mode, which does not ask for a login.
type Authenticator struct {
	store    Store
	password string
	now      func() time.Time
}

// NewAuthenticator binds login checks to the Hub database. An empty password
// disables password login; existing tokens still work.
func NewAuthenticator(store Store, password string) *Authenticator {
	return &Authenticator{store: store, password: password, now: time.Now}
}

// LoginPassword opens an administrator session when the password matches.
func (a *Authenticator) LoginPassword(ctx context.Context, password string) (string, AuthPrincipal, error) {
	if !passwordMatch(password, a.password) {
		return "", AuthPrincipal{}, ErrLoginFailed
	}
	now := a.now().UTC()
	return a.createBrowser(ctx, "管理员", true, []string{"*"}, "", now, now.Add(SessionTTL))
}

// LoginToken accepts only art_ access roots. Browser sessions cannot mint other
// browser sessions. The store rechecks parent validity/scope in the insert TX.
func (a *Authenticator) LoginToken(ctx context.Context, token string) (string, AuthPrincipal, error) {
	record, ok, err := a.lookup(ctx, token)
	if err != nil {
		return "", AuthPrincipal{}, err
	}
	if !ok || record.Kind != KindAccess {
		return "", AuthPrincipal{}, ErrLoginFailed
	}
	now := a.now().UTC()
	expires := now.Add(SessionTTL)
	if record.ExpiresAt.Before(expires) {
		expires = record.ExpiresAt
	}
	if !expires.After(now) {
		return "", AuthPrincipal{}, ErrLoginFailed
	}
	return a.createBrowser(ctx, "浏览器", false, record.AllowedRepos, record.ID, now, expires)
}

// Authenticate resolves a raw session or access token. An empty or unknown
// token returns a zero principal and a nil error.
func (a *Authenticator) Authenticate(ctx context.Context, token string) (AuthPrincipal, error) {
	record, ok, err := a.lookup(ctx, token)
	if err != nil || !ok {
		return AuthPrincipal{}, err
	}
	return principalFrom(record), nil
}

// Logout affects only a browser credential, never its access root or siblings.
func (a *Authenticator) Logout(ctx context.Context, token string) error {
	if !strings.HasPrefix(token, prefixSession) || len(token) > 512 {
		return nil
	}
	return a.store.RevokeAuthSession(ctx, HashToken(token))
}

// IssueToken retains the historical internal signature and grant normalization.
// New HTTP callers use IssueAccessToken after strict stable-repository validation.
func (a *Authenticator) IssueToken(ctx context.Context, label string, repos []string) (string, time.Time, []string, error) {
	issued, err := a.IssueAccessToken(ctx, label, repos)
	if err != nil {
		return "", time.Time{}, nil, err
	}
	return issued.Token, issued.Metadata.ExpiresAt, append([]string(nil), issued.Metadata.AllowedRepos...), nil
}

func (a *Authenticator) IssueAccessToken(ctx context.Context, label string, repos []string) (IssuedAccessToken, error) {
	normalized, err := NormalizeRepos(repos)
	if err != nil {
		return IssuedAccessToken{}, err
	}
	label = strings.TrimSpace(label)
	if label == "" {
		label = "访问令牌"
	}
	if !utf8.ValidString(label) || utf8.RuneCountInString(label) > 80 || strings.IndexFunc(label, unicode.IsControl) >= 0 {
		return IssuedAccessToken{}, errors.New("令牌名称无效")
	}
	raw, hash, err := NewPrefixedToken(prefixAccess)
	if err != nil {
		return IssuedAccessToken{}, err
	}
	id, err := NewID()
	if err != nil {
		return IssuedAccessToken{}, err
	}
	now := a.now().UTC()
	expires := now.Add(SessionTTL)
	in := NewAuthSession{ID: id, TokenHash: hash, Label: label, Kind: KindAccess,
		AllowedRepos: normalized, CreatedAt: now, ExpiresAt: expires}
	if err := a.store.InsertAuthSession(ctx, in); err != nil {
		return IssuedAccessToken{}, err
	}
	return IssuedAccessToken{Token: raw, Metadata: TokenMetadata{
		ID: id, Label: label, AllowedRepos: append([]string(nil), normalized...),
		CreatedAt: now, ExpiresAt: expires, Status: "active",
	}}, nil
}

type tokenCursor struct {
	Version   int    `json:"v"`
	CreatedAt string `json:"createdAt"`
	ID        string `json:"id"`
}

func validOpaqueID(id string) bool {
	return id != "" && len(id) <= 128 && utf8.ValidString(id) && strings.TrimSpace(id) == id && strings.IndexFunc(id, unicode.IsControl) < 0
}

// ListAccessTokens lists metadata only, newest first with an opaque bounded cursor.
func (a *Authenticator) ListAccessTokens(ctx context.Context, cursor string, limit int) (TokenPage, error) {
	if limit == 0 {
		limit = 50
	}
	if limit < 1 || limit > 100 || len(cursor) > 512 {
		return TokenPage{}, ErrInvalidTokenPage
	}
	var after time.Time
	var afterID string
	if cursor != "" {
		body, err := base64.RawURLEncoding.DecodeString(cursor)
		if err != nil || len(body) > 384 {
			return TokenPage{}, ErrInvalidTokenPage
		}
		var next tokenCursor
		if err := json.Unmarshal(body, &next); err != nil || next.Version != 1 || !validOpaqueID(next.ID) {
			return TokenPage{}, ErrInvalidTokenPage
		}
		after, err = time.Parse(time.RFC3339Nano, next.CreatedAt)
		if err != nil || after.IsZero() || after.UTC().Format(time.RFC3339Nano) != next.CreatedAt {
			return TokenPage{}, ErrInvalidTokenPage
		}
		afterID = next.ID
	}
	rows, err := a.store.ListAuthAccessTokens(ctx, after, afterID, limit+1)
	if err != nil {
		return TokenPage{}, err
	}
	page := TokenPage{Tokens: make([]TokenMetadata, 0, limit)}
	now := a.now().UTC()
	for index, row := range rows {
		if index == limit {
			last := page.Tokens[len(page.Tokens)-1]
			body, err := json.Marshal(tokenCursor{Version: 1, CreatedAt: last.CreatedAt.UTC().Format(time.RFC3339Nano), ID: last.ID})
			if err != nil {
				return TokenPage{}, err
			}
			page.NextCursor = base64.RawURLEncoding.EncodeToString(body)
			break
		}
		row.AllowedRepos = append([]string(nil), row.AllowedRepos...)
		row.Status = "active"
		if row.RevokedAt != nil {
			row.Status = "revoked"
		} else if !row.ExpiresAt.After(now) {
			row.Status = "expired"
		}
		page.Tokens = append(page.Tokens, row)
	}
	return page, nil
}

func (a *Authenticator) RevokeAccessToken(ctx context.Context, id string) error {
	if !validOpaqueID(id) {
		return ErrTokenNotFound
	}
	return a.store.RevokeAuthAccessToken(ctx, id, a.now().UTC())
}

type principalContextKey struct{}

// WithPrincipal stores the authenticated caller on a request context.
func WithPrincipal(ctx context.Context, principal AuthPrincipal) context.Context {
	return context.WithValue(ctx, principalContextKey{}, principal)
}

// PrincipalFrom reads the caller stored by WithPrincipal.
func PrincipalFrom(ctx context.Context) (AuthPrincipal, bool) {
	principal, ok := ctx.Value(principalContextKey{}).(AuthPrincipal)
	return principal, ok
}

func (a *Authenticator) createBrowser(ctx context.Context, label string, admin bool, repos []string, parentID string, now, expires time.Time) (string, AuthPrincipal, error) {
	raw, hash, err := NewPrefixedToken(prefixSession)
	if err != nil {
		return "", AuthPrincipal{}, err
	}
	id, err := NewID()
	if err != nil {
		return "", AuthPrincipal{}, err
	}
	if err := a.store.InsertAuthSession(ctx, NewAuthSession{
		ID: id, TokenHash: hash, Label: label, Kind: KindBrowser, ParentTokenID: parentID,
		Admin: admin, AllowedRepos: repos, CreatedAt: now, ExpiresAt: expires,
	}); err != nil {
		return "", AuthPrincipal{}, err
	}
	return raw, principalFrom(AuthRecord{
		ID: id, Label: label, Kind: KindBrowser, ParentTokenID: parentID,
		Admin: admin, AllowedRepos: repos, CreatedAt: now, ExpiresAt: expires,
	}), nil
}

func (a *Authenticator) lookup(ctx context.Context, token string) (AuthRecord, bool, error) {
	kind := ""
	switch {
	case strings.HasPrefix(token, prefixSession) && len(token) > len(prefixSession):
		kind = KindBrowser
	case strings.HasPrefix(token, prefixAccess) && len(token) > len(prefixAccess):
		kind = KindAccess
	default:
		return AuthRecord{}, false, nil
	}
	if len(token) > 512 {
		return AuthRecord{}, false, nil
	}
	now := a.now().UTC()
	record, ok, err := a.store.FindAuthSession(ctx, HashToken(token), now)
	if err != nil || !ok {
		return AuthRecord{}, false, err
	}
	if record.Kind != kind || !validOpaqueID(record.ID) || (record.ParentTokenID != "" && !validOpaqueID(record.ParentTokenID)) || record.CreatedAt.IsZero() || record.CreatedAt.After(now) || !record.ExpiresAt.After(now) {
		return AuthRecord{}, false, nil
	}
	if kind == KindAccess && (record.Admin || record.ParentTokenID != "") {
		return AuthRecord{}, false, nil
	}
	if kind == KindBrowser && ((record.Admin && record.ParentTokenID != "") || (!record.Admin && record.ParentTokenID == "")) {
		return AuthRecord{}, false, nil
	}
	return record, true, nil
}

func principalFrom(record AuthRecord) AuthPrincipal {
	return AuthPrincipal{
		ID: record.ID, Label: record.Label, Admin: record.Admin,
		AllowedRepos: append([]string(nil), record.AllowedRepos...), Authenticated: true,
		Kind: record.Kind, ExpiresAt: record.ExpiresAt,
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

func NewPrefixedToken(prefix string) (string, string, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", "", err
	}
	raw := prefix + base64.RawURLEncoding.EncodeToString(buf[:])
	return raw, HashToken(raw), nil
}

func NewID() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf[:]), nil
}
