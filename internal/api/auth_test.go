package api

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rcss-labs/harbormaster/internal/auth"
	"github.com/rcss-labs/harbormaster/internal/authz"
	"github.com/rcss-labs/harbormaster/internal/model"
	"github.com/rcss-labs/harbormaster/internal/store"
	"github.com/rcss-labs/harbormaster/internal/store/storetest"
)

func authHash() (string, error) { return auth.HashPassword(testPassword) }

type meBody struct {
	ID                 int64          `json:"id"`
	Username           string         `json:"username"`
	Admin              bool           `json:"admin"`
	MustChangePassword bool           `json:"must_change_password"`
	CSRFToken          string         `json:"csrf_token"`
	Perms              map[string]int `json:"perms"`
	Tags               []struct {
		ID      int64  `json:"id"`
		Name    string `json:"name"`
		Color   string `json:"color"`
		Builtin bool   `json:"builtin"`
	} `json:"tags"`
	Accounts []struct {
		ID        int64    `json:"id"`
		Name      string   `json:"name"`
		AccountID string   `json:"account_id"`
		Regions   []string `json:"regions"`
	} `json:"accounts"`
	Regions []string `json:"regions"`
}

func TestLogin_SetsCookieAndCSRF(t *testing.T) {
	srv, _, _ := newTestServer(t)
	c := newAPIClient(t, srv)
	resp := c.post("/api/auth/login", map[string]string{"username": "sam", "password": testPassword})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var cookie *http.Cookie
	for _, ck := range resp.Cookies() {
		if ck.Name == auth.CookieName {
			cookie = ck
		}
	}
	if cookie == nil || !cookie.HttpOnly || cookie.Value == "" {
		t.Fatalf("session cookie = %+v, want HttpOnly with a value", cookie)
	}
	var out struct {
		User meBody `json:"user"`
	}
	decode(t, resp, &out)
	if out.User.Username != "sam" || !out.User.Admin || out.User.CSRFToken == "" {
		t.Fatalf("user = %+v, want sam admin with csrf token", out.User)
	}
}

func TestLogin_WrongPasswordIsGeneric(t *testing.T) {
	srv, _, _ := newTestServer(t)
	for _, tc := range []struct{ user, pw string }{{"sam", "wrong-password-xx"}, {"ghost", "wrong-password-xx"}} {
		resp := newAPIClient(t, srv).post("/api/auth/login", map[string]string{"username": tc.user, "password": tc.pw})
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s: status = %d, want 401", tc.user, resp.StatusCode)
		}
		code, msg := errorCode(t, resp)
		if code != "unauthenticated" || msg != "Wrong username or password." {
			t.Fatalf("%s: %q %q, want unauthenticated / generic message", tc.user, code, msg)
		}
	}
	empty := newAPIClient(t, srv).post("/api/auth/login", map[string]string{"username": "", "password": ""})
	if empty.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("empty fields: status = %d, want 422", empty.StatusCode)
	}
	empty.Body.Close()
}

// The password form is public and every attempt costs an argon2 hash, so one address gets a bounded burst.
func TestLogin_RateLimitedPerIP(t *testing.T) {
	srv, _, _ := newTestServer(t)
	client := newAPIClient(t, srv)
	limited := false
	for range loginBurst + 10 {
		resp := client.post("/api/auth/login", map[string]string{"username": "ghost", "password": "wrong-password-xx"})
		if resp.StatusCode == http.StatusTooManyRequests {
			if code, _ := errorCode(t, resp); code != "rate_limited" {
				t.Fatalf("code = %q, want rate_limited", code)
			}
			limited = true
			break
		}
		resp.Body.Close()
	}
	if !limited {
		t.Fatalf("%d sign-in attempts from one address were all processed, want a 429", loginBurst+10)
	}
}

func TestMe_ShapeForAdminAndUser(t *testing.T) {
	srv, _, st := newTestServer(t)
	ctx := t.Context()
	for _, a := range []store.AWSAccount{
		{Name: "sandbox", AccountID: "111111111111", RoleARN: "arn:aws:iam::111111111111:role/r", ExternalID: "x", Regions: []string{"us-east-1", "eu-west-1"}, Enabled: true},
		{Name: "staging", AccountID: "222222222222", RoleARN: "arn:aws:iam::222222222222:role/r", ExternalID: "x", Regions: []string{"us-east-1"}, Enabled: true},
	} {
		if _, err := st.CreateAccount(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	admin := login(t, srv, "sam", testPassword)
	var a meBody
	decode(t, admin.get("/api/me"), &a)
	if !a.Admin || a.Username != "sam" || a.CSRFToken != admin.csrf {
		t.Fatalf("admin me = %+v", a)
	}
	if len(a.Accounts) != 2 {
		t.Fatalf("admin accounts = %d, want 2 (all enabled)", len(a.Accounts))
	}

	omer := login(t, srv, "omer", testPassword)
	var o meBody
	decode(t, omer.get("/api/me"), &o)
	if o.Admin || o.Username != "omer" {
		t.Fatalf("omer me = %+v", o)
	}
	if o.Accounts == nil || o.Regions == nil || o.Tags == nil || o.Perms == nil {
		t.Fatalf("omer slices/maps must be empty, never null: %+v", o)
	}
	if len(o.Accounts) != 0 || len(o.Regions) != 0 {
		t.Fatalf("omer has no permissions yet but sees accounts=%v regions=%v", o.Accounts, o.Regions)
	}
	if len(o.Tags) == 0 || !o.Tags[0].Builtin {
		t.Fatalf("tags = %+v, want at least the built-in Dev tag", o.Tags)
	}
	var rawMe struct {
		Tags []map[string]any `json:"tags"`
	}
	decode(t, omer.get("/api/me"), &rawMe)
	if _, ok := rawMe.Tags[0]["services_in_effect"]; !ok {
		t.Errorf("me tag has no services_in_effect: %v", rawMe.Tags[0])
	}
	if _, ok := rawMe.Tags[0]["inherited"]; ok {
		t.Errorf("me tag must not emit inherited: %v", rawMe.Tags[0])
	}

	// View on Dev plus one cluster with a service in sandbox/eu-west-1 only: omer sees exactly that account and region.
	omerUser, err := st.GetUserByUsername(ctx, "omer")
	if err != nil {
		t.Fatal(err)
	}
	dev, err := st.DevTag(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetPermission(ctx, omerUser.ID, dev.ID, authz.ActionSet(authz.View)); err != nil {
		t.Fatal(err)
	}
	ck := model.ClusterKey{AccountID: "111111111111", Region: "eu-west-1", Cluster: "apps"}
	if _, err := storetest.Seed(st).UpsertClusters(ctx, []model.Cluster{{Key: ck, PolledAt: time.Now()}}); err != nil {
		t.Fatal(err)
	}
	if _, err := storetest.Seed(st).UpsertServices(ctx, []model.Service{{Key: model.ServiceKey{ClusterKey: ck, Service: "web"}, PolledAt: time.Now()}}); err != nil {
		t.Fatal(err)
	}
	var o2 meBody
	decode(t, omer.get("/api/me"), &o2)
	if len(o2.Accounts) != 1 || o2.Accounts[0].AccountID != "111111111111" ||
		len(o2.Accounts[0].Regions) != 1 || o2.Accounts[0].Regions[0] != "eu-west-1" {
		t.Fatalf("omer accounts = %+v, want sandbox with eu-west-1 only", o2.Accounts)
	}
	if len(o2.Regions) != 1 || o2.Regions[0] != "eu-west-1" || o2.Perms[strconv.FormatInt(int64(dev.ID), 10)] != int(authz.View) {
		t.Fatalf("omer regions=%v perms=%v", o2.Regions, o2.Perms)
	}
}

func TestLogout_ClearsSession(t *testing.T) {
	srv, _, _ := newTestServer(t)
	c := login(t, srv, "sam", testPassword)
	out := c.post("/api/auth/logout", nil)
	out.Body.Close()
	if out.StatusCode != http.StatusNoContent {
		t.Fatalf("logout = %d, want 204", out.StatusCode)
	}
	me := c.get("/api/me")
	me.Body.Close()
	if me.StatusCode != http.StatusUnauthorized {
		t.Fatalf("me after logout = %d, want 401", me.StatusCode)
	}
}

func TestChangePassword(t *testing.T) {
	srv, _, _ := newTestServer(t)
	c := login(t, srv, "omer", testPassword)

	wrong := c.post("/api/auth/password", map[string]string{"current": "nope-nope-nope-1", "new": "another-good-password"})
	if wrong.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong current = %d, want 401", wrong.StatusCode)
	}
	if _, msg := errorCode(t, wrong); msg != "Current password is wrong." {
		t.Fatalf("message = %q", msg)
	}
	short := c.post("/api/auth/password", map[string]string{"current": testPassword, "new": "short"})
	if short.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("short new = %d, want 422", short.StatusCode)
	}
	if code, msg := errorCode(t, short); code != "invalid" || msg != "Use at least 12 characters." {
		t.Fatalf("short: %q %q", code, msg)
	}
	ok := c.post("/api/auth/password", map[string]string{"current": testPassword, "new": "another-good-password"})
	ok.Body.Close()
	if ok.StatusCode != http.StatusNoContent {
		t.Fatalf("change = %d, want 204", ok.StatusCode)
	}
	// The current session survives the change.
	me := c.get("/api/me")
	me.Body.Close()
	if me.StatusCode != http.StatusOK {
		t.Fatalf("me after change = %d, want 200", me.StatusCode)
	}
}

func TestSetup_FlowWhenNoUsers(t *testing.T) {
	srv, _, _, logs := newServerWithLog(t, false)
	c := newAPIClient(t, srv)

	var needed struct {
		Needed bool `json:"needed"`
	}
	decode(t, c.get("/api/auth/setup"), &needed)
	if !needed.Needed {
		t.Fatal("needed = false, want true")
	}

	bad := c.post("/api/auth/setup", map[string]string{"token": "wrong", "username": "root", "password": testPassword})
	if bad.StatusCode != http.StatusForbidden {
		t.Fatalf("bad token = %d, want 403", bad.StatusCode)
	}
	if code, _ := errorCode(t, bad); code != "bad_setup_token" {
		t.Fatalf("code = %q, want bad_setup_token", code)
	}

	token := setupTokenFrom(t, logs)
	resp := c.post("/api/auth/setup", map[string]string{"token": token, "username": "root", "password": testPassword})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("setup = %d, want 200", resp.StatusCode)
	}
	var me meBody
	decode(t, resp, &me)
	if me.Username != "root" || !me.Admin || me.CSRFToken == "" {
		t.Fatalf("me = %+v", me)
	}
	// Signed in by the same response: the cookie works.
	check := c.get("/api/me")
	check.Body.Close()
	if check.StatusCode != http.StatusOK {
		t.Fatalf("me after setup = %d, want 200", check.StatusCode)
	}

	again := c.post("/api/auth/setup", map[string]string{"token": token, "username": "x2", "password": testPassword})
	if again.StatusCode != http.StatusConflict {
		t.Fatalf("second setup = %d, want 409", again.StatusCode)
	}
	again.Body.Close()
}

func TestLogin_RejectsNonJSONContentType(t *testing.T) {
	srv, _, _ := newTestServer(t)
	body := `{"username":"sam","password":"` + testPassword + `"}`
	resp, err := http.Post(srv.URL+"/api/auth/login", "text/plain", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("status = %d, want 415", resp.StatusCode)
	}
	if len(resp.Cookies()) != 0 {
		t.Fatalf("cookies set: %v", resp.Cookies())
	}
	if code, msg := errorCode(t, resp); code != "invalid" || msg != "Send JSON (Content-Type: application/json)." {
		t.Fatalf("%q %q", code, msg)
	}
}

func TestLogin_RevokesSessionPresentedWithTheRequest(t *testing.T) {
	srv, _, _ := newTestServer(t)
	c := login(t, srv, "sam", testPassword)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	var oldCookie *http.Cookie
	for _, ck := range c.http.Jar.Cookies(u) {
		if ck.Name == auth.CookieName {
			oldCookie = ck
		}
	}
	if oldCookie == nil {
		t.Fatal("no session cookie after login")
	}

	// Sign in again while still carrying the first session cookie.
	resp := c.post("/api/auth/login", map[string]string{"username": "sam", "password": testPassword})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("second login: %d", resp.StatusCode)
	}

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/me", nil)
	req.AddCookie(oldCookie)
	stale, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	stale.Body.Close()
	if stale.StatusCode != http.StatusUnauthorized {
		t.Fatalf("old session still valid after a new login: status %d", stale.StatusCode)
	}
}
