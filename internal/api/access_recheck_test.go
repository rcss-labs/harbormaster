package api

import (
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/rcss-labs/harbormaster/internal/authz"
)

// An open terminal is re-checked while it runs: signing out (or having the session revoked) ends the shell
// instead of leaving it usable until the maximum duration.
func TestExecWS_SignOutEndsOpenSession(t *testing.T) {
	r := newExecRig(t, func(s *Server) { s.AccessRecheckInterval = 30 * time.Millisecond })
	id := r.paymentsTask(t)
	c := login(t, r.srv, "sam", testPassword)
	w := r.open(t, c, id, "payments-api", "/bin/sh")
	w.sendText(startFrame(c.csrf))
	connected, _ := w.waitStatus("connected")

	c.post("/api/auth/logout", nil).Body.Close()

	frames, _, code := w.drain()
	if code != wsCloseRevoked {
		t.Fatalf("close code = %d, want %d", code, wsCloseRevoked)
	}
	if last, ok := lastFrameOfType(frames, "status"); !ok || last.Reason != "revoked" {
		t.Fatalf("final status = %+v, want reason revoked", last)
	}
	eventually(t, "SSM session terminated", func() bool {
		s, _ := r.ssm.Session(connected.SessionID)
		return s.Terminated
	})
	eventually(t, "close row", func() bool { return len(r.operations(t, "Closed terminal session%")) == 1 })
	if ops := r.operations(t, "Closed terminal session%"); ops[0].Details["reason"] != "revoked" {
		t.Errorf("close row = %+v", ops[0])
	}
}

// Taking Terminal away from a user ends the shell they already have open.
func TestExecWS_PermissionRemovedEndsOpenSession(t *testing.T) {
	r := newExecRig(t, func(s *Server) { s.AccessRecheckInterval = 30 * time.Millisecond })
	id := r.paymentsTask(t)
	c := login(t, r.srv, "oncall", testPassword)
	w := r.open(t, c, id, "payments-api", "/bin/sh")
	w.sendText(startFrame(c.csrf))
	w.waitStatus("connected")

	oncall, err := r.st.GetUserByUsername(t.Context(), "oncall")
	if err != nil {
		t.Fatal(err)
	}
	subject, err := r.st.LoadSubject(t.Context(), oncall.ID)
	if err != nil {
		t.Fatal(err)
	}
	for tag, actions := range subject.Perms {
		if err := r.st.SetPermission(t.Context(), oncall.ID, tag, actions&^authz.ActionSet(authz.Terminal)); err != nil {
			t.Fatal(err)
		}
	}

	if _, _, code := w.drain(); code != wsCloseRevoked {
		t.Fatalf("close code = %d, want %d", code, wsCloseRevoked)
	}
}

// A session that is still valid and still allowed is left alone by the re-check.
func TestExecWS_RecheckLeavesAllowedSessionOpen(t *testing.T) {
	r := newExecRig(t, func(s *Server) { s.AccessRecheckInterval = 20 * time.Millisecond })
	id := r.paymentsTask(t)
	c := login(t, r.srv, "oncall", testPassword)
	w := r.open(t, c, id, "payments-api", "/bin/sh")
	w.sendText(startFrame(c.csrf))
	connected, _ := w.waitStatus("connected")
	time.Sleep(300 * time.Millisecond)
	if s, _ := r.ssm.Session(connected.SessionID); s.Terminated {
		t.Fatal("session terminated although nothing was revoked")
	}
}

// A live log tail is re-checked the same way.
func TestLogsTail_SignOutEndsTail(t *testing.T) {
	srv, _, _ := tailFixture(t, time.Minute, func(s *Server) { s.AccessRecheckInterval = 30 * time.Millisecond })
	c := login(t, srv, "oncall", testPassword)
	conn := startTail(t, srv, c, paymentsID(), "")
	if ready, err := readFrame(conn, 3*time.Second); err != nil || ready["type"] != "ready" {
		t.Fatalf("ready frame = %v, %v", ready, err)
	}
	c.post("/api/auth/logout", nil).Body.Close()
	if code, reason := expectClose(t, conn); code != websocket.StatusCode(closeForbidden) || reason != tailRevokedMessage {
		t.Fatalf("close = %d %q, want %d and the revoked message", code, reason, closeForbidden)
	}
}

func TestLogsTail_LogsPermissionRemovedEndsTail(t *testing.T) {
	srv, _, st := tailFixture(t, time.Minute, func(s *Server) { s.AccessRecheckInterval = 30 * time.Millisecond })
	c := login(t, srv, "oncall", testPassword)
	conn := startTail(t, srv, c, paymentsID(), "")
	if ready, err := readFrame(conn, 3*time.Second); err != nil || ready["type"] != "ready" {
		t.Fatalf("ready frame = %v, %v", ready, err)
	}
	oncall, err := st.GetUserByUsername(t.Context(), "oncall")
	if err != nil {
		t.Fatal(err)
	}
	subject, err := st.LoadSubject(t.Context(), oncall.ID)
	if err != nil {
		t.Fatal(err)
	}
	for tag, actions := range subject.Perms {
		if err := st.SetPermission(t.Context(), oncall.ID, tag, actions&^authz.ActionSet(authz.Logs)); err != nil {
			t.Fatal(err)
		}
	}
	if code, reason := expectClose(t, conn); code != websocket.StatusCode(closeForbidden) || reason != tailRevokedMessage {
		t.Fatalf("close = %d %q, want %d and the revoked message", code, reason, closeForbidden)
	}
}
