package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func issuedJWT(iat, exp time.Time) string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"HS256"}`)) + "." +
		enc([]byte(fmt.Sprintf(`{"sub":"7","iat":%d,"exp":%d}`, iat.Unix(), exp.Unix()))) + ".sig"
}

// refreshServer is an account service that answers /oauth2/token with answer.
func refreshServer(t *testing.T, answer http.HandlerFunc) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/oauth2/token" || r.FormValue("grant_type") != "refresh_token" ||
			r.FormValue("refresh_token") == "" || r.FormValue("client_id") != oauthDefaultClientID {
			t.Errorf("unexpected refresh request: %s %v", r.URL.Path, r.Form)
		}
		answer(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func issues(token string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"result": "ok", "simulator_token": token, "access_token": token, "refresh_token": "rtn_1"})
	}
}

func rejects(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusBadRequest)
	_, _ = w.Write([]byte(`{"result":"error","error":"invalid_grant"}`))
}

// storeSession logs the current Folder in with a token that expires in ttl.
func storeSession(t *testing.T, accountURL string, ttl time.Duration) {
	t.Helper()
	tmpHome(t)
	for _, k := range []string{envAccountURL, envAccessToken, envExpiresAt, envAPILogin, envAPISecret} {
		t.Setenv(k, "")
	}
	refreshMu.Lock()
	rejectedRefreshToken, lastRefreshErr = "", nil
	refreshMu.Unlock()
	if err := UpdateCurrent(func(f *Folder) {
		f.AccountURL = accountURL
		f.AccessToken = "old"
		f.ExpiresAt = time.Now().Add(ttl)
		f.RefreshToken = "rtn_1"
	}); err != nil {
		t.Fatal(err)
	}
	syncGlobalsFromCurrent()
	t.Cleanup(func() { syncGlobalsFromFolder(nil) })
}

func TestRefresh_ExpiredTokenIsRenewedAndStored(t *testing.T) {
	fresh := issuedJWT(time.Now(), time.Now().Add(time.Hour))
	srv, calls := refreshServer(t, issues(fresh))
	storeSession(t, srv.URL, -time.Hour)

	for range 2 {
		if err := ensureTokenAuth(); err != nil {
			t.Fatal(err)
		}
	}
	if _, got, _, _, _ := authSnapshot(); got != fresh {
		t.Errorf("in-memory token = %q, want the renewed one", got)
	}
	f := Current()
	if f.AccessToken != fresh || f.RefreshToken != "rtn_1" || time.Until(f.ExpiresAt) < 50*time.Minute {
		t.Errorf("stored session was not updated: %+v", f)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("%d refresh requests, want 1", n)
	}
}

// The in-memory token is checked against its expiry on every call, not only
// when it is loaded: a server that runs longer than the token must renew it.
func TestRefresh_LoadedTokenIsRenewedBeforeItExpires(t *testing.T) {
	fresh := issuedJWT(time.Now(), time.Now().Add(time.Hour))
	srv, _ := refreshServer(t, issues(fresh))
	storeSession(t, srv.URL, refreshSkew/2)
	if err := ensureTokenAuth(); err != nil {
		t.Fatal(err)
	}
	if _, got, _, _, _ := authSnapshot(); got != fresh {
		t.Errorf("in-memory token = %q, want the renewed one", got)
	}
}

func TestRefresh_NotNeeded(t *testing.T) {
	srv, calls := refreshServer(t, rejects)
	storeSession(t, srv.URL, time.Hour)
	if err := ensureTokenAuth(); err != nil {
		t.Fatal(err)
	}
	// a token set by hand has no known expiry and is left alone
	if err := UpdateCurrent(func(f *Folder) { f.ExpiresAt = time.Time{} }); err != nil {
		t.Fatal(err)
	}
	if err := ensureTokenAuth(); err != nil {
		t.Fatal(err)
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("%d refresh requests, want none", n)
	}
}

func TestRefresh_ConcurrentCallsShareOneRequest(t *testing.T) {
	srv, calls := refreshServer(t, issues(issuedJWT(time.Now(), time.Now().Add(time.Hour))))
	storeSession(t, srv.URL, -time.Minute)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if err := ensureTokenAuth(); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := calls.Load(); n != 1 {
		t.Errorf("%d refresh requests, want 1", n)
	}
}

func TestRefresh_RejectedAsksForLoginOnce(t *testing.T) {
	srv, calls := refreshServer(t, rejects)
	storeSession(t, srv.URL, -time.Minute)
	for range 3 {
		if err := ensureTokenAuth(); err == nil || !strings.Contains(err.Error(), "Not authenticated") {
			t.Fatalf("err = %v, want a request to log in", err)
		}
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("a dead session was tried %d times, want 1", n)
	}
}

func TestRefresh_OutageKeepsTheSession(t *testing.T) {
	down := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }
	srv, _ := refreshServer(t, down)
	storeSession(t, srv.URL, -time.Minute)
	err := ensureTokenAuth()
	if err == nil || !strings.Contains(err.Error(), "could not be renewed") {
		t.Fatalf("err = %v, want one that asks to retry", err)
	}
	if f := Current(); f.RefreshToken != "rtn_1" {
		t.Error("an outage dropped the refresh token")
	}

	// a token that is still valid keeps working through the outage
	storeSession(t, srv.URL, refreshSkew/2)
	if err := ensureTokenAuth(); err != nil {
		t.Errorf("a valid token was refused during an outage: %v", err)
	}
}

func TestRefresh_RejectedFallsBackToOtherCredentials(t *testing.T) {
	srv, _ := refreshServer(t, rejects)
	storeSession(t, srv.URL, -time.Minute)
	t.Setenv(envAccessToken, "env-token")
	if err := ensureTokenAuth(); err != nil {
		t.Fatal(err)
	}
	if _, got, _, _, _ := authSnapshot(); got != "env-token" {
		t.Errorf("token = %q, want the one from the environment", got)
	}
}

// A login or a logout that happens while the request is in flight wins.
func TestRefresh_DoesNotOverwriteANewerLogin(t *testing.T) {
	fresh := issuedJWT(time.Now(), time.Now().Add(time.Hour))
	for name, meanwhile := range map[string]func() error{
		"login": func() error {
			return UpdateCurrent(func(f *Folder) {
				f.AccessToken, f.RefreshToken, f.ExpiresAt = "other", "rtn_2", time.Now().Add(time.Hour)
			})
		},
		"logout": RemoveCurrent,
	} {
		t.Run(name, func(t *testing.T) {
			srv, _ := refreshServer(t, func(w http.ResponseWriter, r *http.Request) {
				if err := meanwhile(); err != nil {
					t.Error(err)
				}
				issues(fresh)(w, r)
			})
			storeSession(t, srv.URL, -time.Minute)
			_ = ensureTokenAuth()
			if f := Current(); f != nil && f.AccessToken != "other" {
				t.Errorf("stored token = %q", f.AccessToken)
			}
			if name == "logout" && Current() != nil {
				t.Error("the refresh brought back a folder that logged out")
			}
		})
	}
}

func TestRefresh_ErrorsDoNotCarryTokens(t *testing.T) {
	srv, _ := refreshServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"result":"error","refresh_token":"SECRET"}`))
	})
	storeSession(t, srv.URL, -time.Minute)
	err := refreshStoredToken(t.Context())
	if err == nil || errors.Is(err, errRefreshRejected) || strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), "rtn_1") {
		t.Errorf("err = %v", err)
	}
}

// The expiry follows this machine's clock, whichever way it is off.
func TestIssuedTokenExpiry(t *testing.T) {
	for _, skew := range []time.Duration{0, 10 * time.Minute, -10 * time.Minute} {
		serverNow := time.Now().Add(skew)
		got := time.Until(issuedTokenExpiry(issuedJWT(serverNow, serverNow.Add(time.Hour))))
		if got < 59*time.Minute || got > 61*time.Minute {
			t.Errorf("clock off by %s: the token expires in %s, want about an hour", skew, got)
		}
	}
	if got := issuedTokenExpiry("opaque"); !got.IsZero() {
		t.Errorf("an opaque token expires at %v, want no known expiry", got)
	}
}

// Tokens of one account service are never offered to another.
func TestLogin_AccountChangeDropsTokens(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	storeSession(t, srv.URL, time.Hour)
	// API-key arguments keep the login off the browser flow
	_, _ = handleLogin(t.Context(), map[string]interface{}{
		"account_url": srv.URL + "/", "workspace_id": "i1", "api_login": "1", "api_secret": "s"})
	if _, got, _, _, _ := authSnapshot(); got != "old" {
		t.Errorf("a trailing slash dropped the token, got %q", got)
	}
	_, _ = handleLogin(t.Context(), map[string]interface{}{
		"account_url": "http://127.0.0.1:1", "workspace_id": "i1", "api_login": "1", "api_secret": "s"})
	if _, got, _, _, _ := authSnapshot(); got != "" {
		t.Errorf("the old account's token survived the switch: %q", got)
	}
}
