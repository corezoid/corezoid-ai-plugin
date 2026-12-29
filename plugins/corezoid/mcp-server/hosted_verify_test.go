package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeIssuer accepts only the token "good" and answers "down" with a 503.
func fakeIssuer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch {
		case r.URL.Path != "/face/api/1/workspaces":
			w.WriteHeader(http.StatusNotFound)
		case r.Header.Get("Authorization") == "Simulator good":
			_, _ = w.Write([]byte(`{}`))
		case r.Header.Get("Authorization") == "Simulator down":
			w.WriteHeader(http.StatusServiceUnavailable)
		case r.Header.Get("Authorization") == "Simulator malformed":
			w.WriteHeader(http.StatusBadRequest)
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	t.Cleanup(ts.Close)
	return ts, &calls
}

func TestTokenVerifierCachesClearAnswersOnly(t *testing.T) {
	issuer, calls := fakeIssuer(t)
	v := newTokenVerifier(issuer.URL+"/face/api/1/workspaces", true)
	now := time.Now()
	v.now = func() time.Time { return now }
	ask := func(token string, want tokenVerdict, wantCalls int32) {
		t.Helper()
		if got := v.verify(context.Background(), token); got != want {
			t.Errorf("%s: verdict %s, want %s", token, got, want)
		}
		if got := calls.Load(); got != wantCalls {
			t.Errorf("%s: issuer calls %d, want %d", token, got, wantCalls)
		}
	}
	ask("good", tokenValid, 1)
	ask("good", tokenValid, 1)
	ask("bad", tokenInvalid, 2)
	ask("bad", tokenInvalid, 2)
	ask("down", tokenUnknown, 3)
	ask("down", tokenUnknown, 4)
	now = now.Add(verifyInvalidTTL + time.Second)
	ask("good", tokenValid, 4)
	ask("bad", tokenInvalid, 5)
	now = now.Add(verifyValidTTL)
	ask("good", tokenValid, 6)
}

// A token so long that the proxy of the issuer answers 400 must not pass as "unknown".
func TestTokenVerifierMalformedOrOversizedIsInvalid(t *testing.T) {
	issuer, calls := fakeIssuer(t)
	v := newTokenVerifier(issuer.URL+"/face/api/1/workspaces", true)
	if got := v.verify(context.Background(), "malformed"); got != tokenInvalid {
		t.Errorf("400 from the issuer: verdict %s, want %s", got, tokenInvalid)
	}
	if got := v.verify(context.Background(), strings.Repeat("a", verifyMaxToken+1)); got != tokenInvalid {
		t.Errorf("oversized token: verdict %s, want %s", got, tokenInvalid)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("issuer calls %d, want 1: an oversized token is not sent", got)
	}
}

func TestTokenVerifierUnreachableIssuerIsUnknown(t *testing.T) {
	ts := httptest.NewServer(http.NotFoundHandler())
	ts.Close()
	if got := newTokenVerifier(ts.URL, true).verify(context.Background(), "good"); got != tokenUnknown {
		t.Errorf("verdict %s, want unknown", got)
	}
}

func TestHostedTokenVerifyModes(t *testing.T) {
	issuer, _ := fakeIssuer(t)
	const list = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	for _, tc := range []struct {
		mode, token string
		want        int
	}{
		{"", "bad", 200}, {"observe", "bad", 200},
		{"enforce", "bad", 401}, {"enforce", "good", 200}, {"enforce", "down", 200},
	} {
		cfg := testHostedCfg
		cfg.AuthServerURL = issuer.URL
		cfg.TokenVerify = tc.mode
		ts := httptest.NewServer(newHostedHandler(cfg))
		status, header, _ := hostedPost(t, ts.URL+"/mcp", "Bearer "+tc.token, list)
		ts.Close()
		if status != tc.want {
			t.Errorf("mode %q token %q: status %d, want %d", tc.mode, tc.token, status, tc.want)
		}
		if ch := header.Get("WWW-Authenticate"); tc.want == 401 && (!strings.Contains(ch, `error="invalid_token"`) || !strings.Contains(ch, "resource_metadata=")) {
			t.Errorf("WWW-Authenticate = %q", ch)
		}
	}
}

func TestLoadHostedConfigTokenVerify(t *testing.T) {
	for v, ok := range map[string]bool{"": true, "off": true, "Observe": true, "enforce": true, "yes": false} {
		t.Setenv("COREZOID_HOSTED_TOKEN_VERIFY", v)
		if _, err := loadHostedConfig(":0"); (err == nil) != ok {
			t.Errorf("%q: err = %v", v, err)
		}
	}
}
