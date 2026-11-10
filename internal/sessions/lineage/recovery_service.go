package lineage

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"strings"
	"time"
)

// RecoveryOptions configures the recovery service. Enabled is false by default and is fixed at
// construction. No request can change it. The admin methods do not read Enabled, so trust records
// can be registered while the service is off. Future task methods must check it before they issue.
type RecoveryOptions struct {
	Enabled bool
	Now     func() time.Time
	// Random supplies challenge nonces. NewRecoveryService defaults it to crypto/rand.Reader.
	Random io.Reader
	// VerifyPackage builds the verified facts that a challenge binds. Nil means no task can be issued.
	VerifyPackage func(context.Context, State, Copy, Checkpoint) (RecoveryPackage, error)
}

// RecoveryPackage holds the verified facts a challenge binds to one original native session.
type RecoveryPackage struct {
	OriginalSessionID    string
	Agent                string
	SourceAdapterVersion string
	SessionScope         string
}

// RecoveryStore is the explicit recovery transaction port. A storage adapter
// either implements it or recovery is unavailable; callers never discover the
// capability by downcasting an ordinary transaction.
type RecoveryStore interface {
	RecoveryTransaction(context.Context, func(RecoveryTransaction) error) error
}

// RecoveryService manages recovery trust records for administrators. Task issue and submit are
// not part of this type yet.
type RecoveryService struct {
	store RecoveryStore
	opts  RecoveryOptions
}

// NewRecoveryService returns a service with recovery disabled unless opts.Enabled is true.
func NewRecoveryService(store RecoveryStore, opts RecoveryOptions) *RecoveryService {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Random == nil {
		opts.Random = rand.Reader
	}
	return &RecoveryService{store: store, opts: opts}
}

// serviceEnabled reports the fixed service switch for future task methods.
func (s *RecoveryService) serviceEnabled() bool { return s.opts.Enabled }

// transaction runs fn inside the explicit recovery transaction.
func (s *RecoveryService) transaction(ctx context.Context, fn func(RecoveryTransaction) error) error {
	if s.store == nil {
		return ErrUnsupported
	}
	return s.store.RecoveryTransaction(ctx, fn)
}

// requireAdmin refuses a caller with no principal and a caller that is not an administrator.
func requireAdmin(c Caller) error {
	if c.Principal == "" || !c.Admin {
		return ErrForbidden
	}
	return nil
}

// checkRevocation validates the identifiers and the reason. Its errors are fixed strings that never
// echo the input.
func checkRevocation(reason string, ids ...string) error {
	for _, id := range ids {
		if !validID(id) {
			return recoveryErr("recovery identifier is invalid")
		}
	}
	if strings.TrimSpace(reason) == "" || len(reason) > 256 || strings.ContainsAny(reason, "\x00\r\n") {
		return recoveryErr("reason must be one non-empty line of at most 256 bytes")
	}
	return nil
}

// RegisterTrustKey stores a trust key and returns the stored record. The service sets CreatedAt. A
// repeat of a stored key keeps the first CreatedAt, even when the clock has moved. A key cannot be
// registered revoked, and a stored revocation is never cleared.
func (s *RecoveryService) RegisterTrustKey(ctx context.Context, caller Caller, key RecoveryTrustKey) (RecoveryTrustKey, error) {
	if err := requireAdmin(caller); err != nil {
		return RecoveryTrustKey{}, err
	}
	if key.RevokedAt != nil {
		return RecoveryTrustKey{}, recoveryErr("trust key cannot be registered as revoked")
	}
	var out RecoveryTrustKey
	err := s.transaction(ctx, func(tx RecoveryTransaction) error {
		key.CreatedAt = s.opts.Now().UTC()
		if err := key.Validate(); err != nil {
			return err
		}
		stored, err := tx.RecoveryTrustKey(key.ID)
		if err == nil {
			key.CreatedAt = stored.CreatedAt
		} else if !errors.Is(err, ErrMissing) {
			return err
		}
		if err := tx.PutRecoveryTrustKey(key); err != nil {
			return err
		}
		out, err = tx.RecoveryTrustKey(key.ID)
		return err
	})
	return out, err
}

// RegisterProfile stores a profile version. CreatedAt follows the same rules as RegisterTrustKey.
// Enabled is the administrator's version policy. It does not lift the service-wide switch.
func (s *RecoveryService) RegisterProfile(ctx context.Context, caller Caller, profile RecoveryProfile) (RecoveryProfile, error) {
	if err := requireAdmin(caller); err != nil {
		return RecoveryProfile{}, err
	}
	if profile.RevokedAt != nil {
		return RecoveryProfile{}, recoveryErr("profile cannot be registered as revoked")
	}
	var out RecoveryProfile
	err := s.transaction(ctx, func(tx RecoveryTransaction) error {
		profile.CreatedAt = s.opts.Now().UTC()
		if err := profile.Validate(); err != nil {
			return err
		}
		stored, err := tx.RecoveryProfile(profile.ID, profile.Version)
		if err == nil {
			profile.CreatedAt = stored.CreatedAt
		} else if !errors.Is(err, ErrMissing) {
			return err
		}
		if err := tx.PutRecoveryProfile(profile); err != nil {
			return err
		}
		out, err = tx.RecoveryProfile(profile.ID, profile.Version)
		return err
	})
	return out, err
}

// RevokeTrustKey revokes a key. Revoking a key that is already revoked changes nothing.
func (s *RecoveryService) RevokeTrustKey(ctx context.Context, caller Caller, id, reason string) error {
	if err := requireAdmin(caller); err != nil {
		return err
	}
	if err := checkRevocation(reason, id); err != nil {
		return err
	}
	return s.transaction(ctx, func(tx RecoveryTransaction) error {
		return tx.RevokeRecoveryTrustKey(id, s.opts.Now().UTC(), reason)
	})
}

// RevokeProfile revokes one profile version. Revoking a version that is already revoked changes nothing.
func (s *RecoveryService) RevokeProfile(ctx context.Context, caller Caller, id, version, reason string) error {
	if err := requireAdmin(caller); err != nil {
		return err
	}
	if err := checkRevocation(reason, id, version); err != nil {
		return err
	}
	return s.transaction(ctx, func(tx RecoveryTransaction) error {
		return tx.RevokeRecoveryProfile(id, version, s.opts.Now().UTC(), reason)
	})
}

// RevokeAcceptance revokes an acceptance. The raw lineage must be readable by the caller's repo
// grants. An administrator always passes that check.
func (s *RecoveryService) RevokeAcceptance(ctx context.Context, caller Caller, id, reason string) error {
	if err := requireAdmin(caller); err != nil {
		return err
	}
	if err := checkRevocation(reason, id); err != nil {
		return err
	}
	return s.transaction(ctx, func(tx RecoveryTransaction) error {
		acc, err := tx.RecoveryAcceptance(id)
		if err != nil {
			return err
		}
		state, err := tx.RecoveryState(acc.LineageID)
		if err != nil {
			return err
		}
		if !allowed(caller, state.RepoKey) {
			return ErrForbidden
		}
		return tx.RevokeRecoveryAcceptance(id, s.opts.Now().UTC(), reason)
	})
}

// TrustKeys lists every trust key, including revoked ones.
func (s *RecoveryService) TrustKeys(ctx context.Context, caller Caller) ([]RecoveryTrustKey, error) {
	if err := requireAdmin(caller); err != nil {
		return nil, err
	}
	var out []RecoveryTrustKey
	err := s.transaction(ctx, func(tx RecoveryTransaction) error {
		var err error
		out, err = tx.RecoveryTrustKeys()
		return err
	})
	return out, err
}

// Profiles lists every profile version, including revoked ones.
func (s *RecoveryService) Profiles(ctx context.Context, caller Caller) ([]RecoveryProfile, error) {
	if err := requireAdmin(caller); err != nil {
		return nil, err
	}
	var out []RecoveryProfile
	err := s.transaction(ctx, func(tx RecoveryTransaction) error {
		var err error
		out, err = tx.RecoveryProfiles()
		return err
	})
	return out, err
}
