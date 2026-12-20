package gdpr

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/alexedwards/scs/v2"
)

// Sessions is the source for the sessions a person is signed in with, found
// by the user ID the application puts in the session under key ("userID"
// for `tjo make auth`). Erasing them signs the person out on every device.
//
// It reads every session in the store, so the store must be able to list
// them: the SQL stores and the memory store of package session can, and
// scs's own memory store can.
func Sessions(sm *scs.SessionManager, key string) (Source, error) {
	if sm == nil {
		return nil, errors.New("gdpr: Sessions needs a session manager")
	}
	if key == "" {
		return nil, errors.New("gdpr: Sessions needs the key the user ID is stored under")
	}
	switch sm.Store.(type) {
	case scs.IterableCtxStore, scs.IterableStore:
	default:
		// scs's Iterate panics on such a store; say so here instead.
		return nil, fmt.Errorf("gdpr: the session store %T cannot list its sessions", sm.Store)
	}
	return sessions{sm: sm, key: key}, nil
}

type sessions struct {
	sm  *scs.SessionManager
	key string
}

func (s sessions) Name() string { return "sessions" }

// mine reports whether the session in ctx is the subject's. The user ID may
// be stored as a number or as text.
func (s sessions) mine(ctx context.Context, sub Subject) bool {
	v := s.sm.Get(ctx, s.key)
	return v != nil && fmt.Sprint(v) == sub.ID
}

type sessionRecord struct {
	TokenSHA256 string    `json:"token_sha256"`
	ExpiresAt   time.Time `json:"expires_at"`
}

// Export lists the subject's sessions by a hash of the token, which
// identifies the session to the person without being one, and when each
// expires. The session's values are not exported: they hold the CSRF token
// and other secrets.
func (s sessions) Export(ctx context.Context, sub Subject) (any, error) {
	out := []sessionRecord{}
	err := s.sm.Iterate(ctx, func(ctx context.Context) error {
		if s.mine(ctx, sub) {
			sum := sha256.Sum256([]byte(s.sm.Token(ctx)))
			out = append(out, sessionRecord{TokenSHA256: hex.EncodeToString(sum[:]), ExpiresAt: s.sm.Deadline(ctx).UTC()})
		}
		return nil
	})
	return out, err
}

// Erase destroys the subject's sessions.
func (s sessions) Erase(ctx context.Context, sub Subject) error {
	return s.sm.Iterate(ctx, func(ctx context.Context) error {
		if s.mine(ctx, sub) {
			return s.sm.Destroy(ctx)
		}
		return nil
	})
}
