package api

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/rcss-labs/harbormaster/internal/auth"
	"github.com/rcss-labs/harbormaster/internal/authz"
	"github.com/rcss-labs/harbormaster/internal/store"
)

// accessRecheckFailures is how many re-checks in a row may fail on a store error before the connection is
// ended anyway: one slow query must not drop a shell, but a store that stays down must not keep it open.
const accessRecheckFailures = 3

// watchAccess keeps a long-lived connection honest. The middleware authorised the request once, before the
// socket opened; from then on, every AccessRecheckInterval, this re-checks that the session is still valid
// and that allowed still holds for the user's current permissions. The first time it does not (signed out,
// user deleted, permission removed) it calls revoke once and stops. stop ends the watch.
func (s *Server) watchAccess(r *http.Request, allowed func(ctx context.Context, subject authz.Subject) (bool, error), revoke func()) (stop func()) {
	sess, ok := auth.SessionFrom(r.Context())
	if !ok {
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(s.AccessRecheckInterval)
		defer ticker.Stop()
		failures := 0
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
			}
			ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Second)
			subject, err := s.Auth.Recheck(ctx, sess)
			stillAllowed := false
			if err == nil {
				stillAllowed, err = allowed(ctx, subject)
			}
			cancel()
			switch {
			case errors.Is(err, store.ErrNotFound): // includes auth.ErrUnauthenticated
			case err != nil:
				failures++
				s.log().Warn("re-check access of an open connection", "error", err, "failures", failures)
				if failures < accessRecheckFailures {
					continue
				}
			case stillAllowed:
				failures = 0
				continue
			}
			select {
			case <-done:
			default:
				revoke()
			}
			return
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { close(done) }) }
}
