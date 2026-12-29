package main

// Token verification for the hosted server.
//
// The issuer is asked once per token and the answer is cached. A 401
// or "malformed request" (400, 413, 414, 431) from the issuer refuses a
// request. A timeout, a 5xx or any other answer lets it through, so an outage of the issuer does not take this server down.
// An unreachable issuer is not asked again for verifyPause. Parallel requests
// with one token share one question, and a request over verifyMaxParallel open
// questions goes through unchecked.

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"time"
)

type tokenVerdict string

const (
	tokenValid   tokenVerdict = "valid"
	tokenInvalid tokenVerdict = "invalid"
	tokenUnknown tokenVerdict = "unknown"
)

const (
	verifyTimeout    = 3 * time.Second
	verifyValidTTL   = 5 * time.Minute
	verifyInvalidTTL = time.Minute
	verifyUnknownTTL = 10 * time.Second // an answer that is neither 200 nor 401
	verifyPause      = 10 * time.Second // after a timeout or a failed connection

	verifyMaxEntries  = 10000
	verifyMaxParallel = 16
	verifyMaxTokenLen = 8 << 10 // longer is no token: refused without asking
)

type verifiedToken struct {
	verdict tokenVerdict
	until   time.Time
}

// verifyCall is a question in progress; verdict is set before done is closed.
type verifyCall struct {
	done    chan struct{}
	verdict tokenVerdict
}

// tokenVerifier asks the authorization server whether a token is alive.
// Only hashes of tokens are kept.
type tokenVerifier struct {
	url     string // an Account endpoint that answers 401 to a dead token
	enforce bool   // false: only report the verdict in the access log
	client  *http.Client
	now     func() time.Time

	mu          sync.Mutex
	known       map[[sha256.Size]byte]verifiedToken
	asking      map[[sha256.Size]byte]*verifyCall
	pausedUntil time.Time
}

// newTokenVerifier returns nil (no verification) for an empty url.
func newTokenVerifier(url string, enforce bool) *tokenVerifier {
	if url == "" {
		return nil
	}
	return &tokenVerifier{
		url:     url,
		enforce: enforce,
		client: &http.Client{
			Timeout: verifyTimeout,
			// The token goes to the configured address only.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		now:    time.Now,
		known:  map[[sha256.Size]byte]verifiedToken{},
		asking: map[[sha256.Size]byte]*verifyCall{},
	}
}

func (v *tokenVerifier) verify(ctx context.Context, token string) tokenVerdict {
	if len(token) > verifyMaxTokenLen {
		return tokenInvalid
	}
	key := sha256.Sum256([]byte(token))
	v.mu.Lock()
	if hit, ok := v.known[key]; ok && v.now().Before(hit.until) {
		v.mu.Unlock()
		return hit.verdict
	}
	if call, ok := v.asking[key]; ok {
		v.mu.Unlock()
		select {
		case <-call.done:
			return call.verdict
		case <-ctx.Done():
			return tokenUnknown
		}
	}
	if v.now().Before(v.pausedUntil) || len(v.asking) >= verifyMaxParallel {
		v.mu.Unlock()
		return tokenUnknown
	}
	call := &verifyCall{done: make(chan struct{}), verdict: tokenUnknown}
	v.asking[key] = call
	v.mu.Unlock()

	// Detached from the caller: other requests may wait for this answer, and a
	// client that hangs up must not look like an unreachable issuer. The
	// client's timeout still bounds it.
	verdict, down := v.ask(context.WithoutCancel(ctx), token)

	v.mu.Lock()
	defer v.mu.Unlock()
	call.verdict = verdict
	delete(v.asking, key)
	close(call.done)
	if down {
		v.pausedUntil = v.now().Add(verifyPause)
		return verdict
	}
	ttl := verifyUnknownTTL
	switch verdict {
	case tokenValid:
		ttl = verifyValidTTL
	case tokenInvalid:
		ttl = verifyInvalidTTL
	}
	if len(v.known) >= verifyMaxEntries {
		v.known = map[[sha256.Size]byte]verifiedToken{}
	}
	v.known[key] = verifiedToken{verdict: verdict, until: v.now().Add(ttl)}
	return verdict
}

// ask puts the question to the issuer; down reports that the issuer itself is
// unreachable, as opposed to a request that failed because of this token.
func (v *tokenVerifier) ask(ctx context.Context, token string) (verdict tokenVerdict, down bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.url, nil)
	if err != nil {
		return tokenUnknown, false
	}
	// Account knows its OAuth tokens under the Simulator scheme. With Bearer,
	// and on /oauth2/userinfo with either scheme, a live token gets 401 too.
	req.Header.Set("Authorization", "Simulator "+token)
	resp, err := v.client.Do(req)
	if err != nil {
		return tokenUnknown, issuerDown(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	switch resp.StatusCode {
	case http.StatusOK:
		return tokenValid, false
	case http.StatusUnauthorized, http.StatusBadRequest, http.StatusRequestEntityTooLarge,
		http.StatusRequestURITooLong, http.StatusRequestHeaderFieldsTooLarge:
		// The token is the only part of the question that comes from the caller,
		// so "your request is malformed" is an answer about the token.
		return tokenInvalid, false
	default:
		return tokenUnknown, false
	}
}

// issuerDown reports a timeout or a failed connection. Any other error may be
// caused by the caller's token, and must not stop the check for everyone.
func issuerDown(err error) bool {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}
