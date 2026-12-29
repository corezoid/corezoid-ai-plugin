package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	t.Cleanup(ts.Close)
	return ts, &calls
}

func TestTokenVerifierCachesAnswers(t *testing.T) {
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
	ask("down", tokenUnknown, 3)
	now = now.Add(verifyUnknownTTL + time.Second)
	ask("down", tokenUnknown, 4)
	ask("bad", tokenInvalid, 4)
	now = now.Add(verifyInvalidTTL)
	ask("good", tokenValid, 4)
	ask("bad", tokenInvalid, 5)
	now = now.Add(verifyValidTTL)
	ask("good", tokenValid, 6)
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

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestTokenVerifierPausesWhenIssuerIsUnreachable(t *testing.T) {
	var calls int
	v := newTokenVerifier("https://issuer.example", true)
	now := time.Now()
	v.now = func() time.Time { return now }
	v.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return nil, &net.OpError{Op: "dial", Err: errors.New("refused")}
	})
	for _, token := range []string{"a", "a", "b"} {
		if got := v.verify(context.Background(), token); got != tokenUnknown {
			t.Errorf("%s: verdict %s, want unknown", token, got)
		}
	}
	if calls != 1 {
		t.Errorf("issuer calls %d, want 1 during the pause", calls)
	}
	now = now.Add(verifyPause)
	v.verify(context.Background(), "a")
	if calls != 2 {
		t.Errorf("issuer calls %d, want 2 after the pause", calls)
	}
}

func TestTokenVerifierClientHangupDoesNotPause(t *testing.T) {
	issuer, _ := fakeIssuer(t)
	v := newTokenVerifier(issuer.URL+"/face/api/1/workspaces", true)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	v.verify(ctx, "good")
	if got := v.verify(context.Background(), "bad"); got != tokenInvalid {
		t.Errorf("verdict %s, want invalid", got)
	}
}

func TestTokenVerifierSharesAndCapsQuestions(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	v := newTokenVerifier("https://issuer.example", true)
	v.client.Timeout = 0
	v.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		<-release
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})
	var wg sync.WaitGroup
	for i := 0; i < verifyMaxParallel; i++ {
		for j := 0; j < 3; j++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if got := v.verify(context.Background(), fmt.Sprintf("t%d", i)); got != tokenValid {
					t.Errorf("t%d: verdict %s, want valid", i, got)
				}
			}()
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for calls.Load() < verifyMaxParallel && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := v.verify(context.Background(), "extra"); got != tokenUnknown {
		t.Errorf("over the cap: verdict %s, want unknown", got)
	}
	close(release)
	wg.Wait()
	if got := calls.Load(); got != verifyMaxParallel {
		t.Errorf("issuer calls %d, want %d", got, verifyMaxParallel)
	}
}

// A request over the per-token limit is refused before the issuer is asked.
func TestHostedLimiterRunsBeforeTokenVerify(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	issuer := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(entered)
		<-release
	}))
	defer issuer.Close()
	cfg := testHostedCfg
	cfg.AuthServerURL = issuer.URL
	cfg.TokenVerify = "enforce"
	cfg.MaxConcurrentPerToken = 1
	ts := httptest.NewServer(newHostedHandler(cfg))
	defer ts.Close()
	const ping = `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	done := make(chan struct{})
	go func() {
		defer close(done)
		hostedPost(t, ts.URL+"/mcp", "Bearer good", ping)
	}()
	<-entered
	if status, _, _ := hostedPost(t, ts.URL+"/mcp", "Bearer good", ping); status != http.StatusTooManyRequests {
		t.Errorf("status %d, want 429", status)
	}
	close(release)
	<-done
}

func TestLoadHostedConfigVerifyNeedsHTTPSIssuer(t *testing.T) {
	for _, tc := range []struct {
		mode, issuer string
		ok           bool
	}{
		{"enforce", "https://account.example.com", true},
		{"enforce", "http://account.example.com", false},
		{"observe", "account.example.com", false},
		{"observe", "https://user:pw@account.example.com", false},
		{"off", "http://account.example.com", true},
	} {
		t.Setenv("COREZOID_HOSTED_TOKEN_VERIFY", tc.mode)
		t.Setenv("COREZOID_HOSTED_AUTH_SERVER_URL", tc.issuer)
		if _, err := loadHostedConfig(":0"); (err == nil) != tc.ok {
			t.Errorf("%s %s: err = %v", tc.mode, tc.issuer, err)
		}
	}
}

// One caller's odd token must not switch the check off for the others.
func TestTokenVerifierBadRequestDoesNotPause(t *testing.T) {
	calls := 0
	v := newTokenVerifier("https://issuer.example", true)
	v.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Header.Get("Authorization") == "Simulator odd" {
			return nil, &net.OpError{Op: "write", Err: errors.New("broken pipe")}
		}
		return &http.Response{StatusCode: http.StatusUnauthorized, Body: http.NoBody}, nil
	})
	for _, tc := range []struct {
		token string
		want  tokenVerdict
		calls int
	}{
		{"odd", tokenUnknown, 1},
		{"odd", tokenUnknown, 1},
		{"bad", tokenInvalid, 2},
		{strings.Repeat("x", verifyMaxTokenLen+1), tokenInvalid, 2},
	} {
		if got := v.verify(context.Background(), tc.token); got != tc.want || calls != tc.calls {
			t.Errorf("%.8s: verdict %s after %d calls, want %s after %d", tc.token, got, calls, tc.want, tc.calls)
		}
	}
}

func TestTokenVerifierPausesOnTimeout(t *testing.T) {
	release := make(chan struct{})
	var calls atomic.Int32
	issuer := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		calls.Add(1)
		<-release
	}))
	defer issuer.Close()
	defer close(release)
	v := newTokenVerifier(issuer.URL, true)
	v.client.Timeout = 50 * time.Millisecond
	v.verify(context.Background(), "a")
	v.verify(context.Background(), "b")
	if got := calls.Load(); got != 1 {
		t.Errorf("issuer calls %d, want 1", got)
	}
}

// The proxy of the issuer answers 400 to a token that does not fit its header
// buffer; that is an answer about the token, not an outage.
func TestTokenVerifierMalformedIsInvalid(t *testing.T) {
	for _, code := range []int{http.StatusBadRequest, http.StatusRequestEntityTooLarge,
		http.StatusRequestURITooLong, http.StatusRequestHeaderFieldsTooLarge} {
		v := newTokenVerifier("https://issuer.example", true)
		v.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: code, Body: http.NoBody}, nil
		})
		if got := v.verify(context.Background(), "long"); got != tokenInvalid {
			t.Errorf("issuer answered %d: verdict %s, want %s", code, got, tokenInvalid)
		}
	}
}
