package auth

import (
	"context"
	"errors"

	"github.com/rcss-labs/harbormaster/internal/authz"
	"github.com/rcss-labs/harbormaster/internal/store"
)

// Recheck is for connections that outlive the request that authenticated them (the terminal and the live log
// tail). It reports whether sess is still a valid session of an existing human user and returns that user's
// current subject, so the caller can re-test the permission it was opened with. A session that was signed
// out, expired or revoked, or whose user is gone, is ErrUnauthenticated. Unlike Authenticate it neither
// refreshes last-seen nor deletes anything: an open socket is not user activity.
func (a *Service) Recheck(ctx context.Context, sess store.Session) (authz.Subject, error) {
	current, err := a.store.GetSession(ctx, sess.IDHash)
	if errors.Is(err, store.ErrNotFound) {
		return authz.Subject{}, ErrUnauthenticated
	}
	if err != nil {
		return authz.Subject{}, err
	}
	now := a.now()
	if now.After(current.LastSeenAt.Add(a.cfg.SessionIdle)) || now.After(current.CreatedAt.Add(a.cfg.SessionAbsolute)) ||
		(current.NotAfter != nil && now.After(*current.NotAfter)) {
		return authz.Subject{}, ErrUnauthenticated
	}
	user, err := a.store.GetUser(ctx, current.UserID)
	if errors.Is(err, store.ErrNotFound) {
		return authz.Subject{}, ErrUnauthenticated
	}
	if err != nil {
		return authz.Subject{}, err
	}
	if user.Kind != store.UserKindHuman {
		return authz.Subject{}, ErrUnauthenticated
	}
	subject, err := a.store.LoadSubject(ctx, user.ID)
	if errors.Is(err, store.ErrNotFound) {
		return authz.Subject{}, ErrUnauthenticated
	}
	return subject, err
}
