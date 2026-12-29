package main

// Token verification for the hosted server (SEC-2123).
//
// Without it any string in "Authorization: Bearer …" opens the tool catalogue
// with HTTP 200, and a wrong token shows up only as an isError tool result,
// which rate limits and monitoring at the edge do not see.
//
// The issuer is asked once per token and the answer is cached. A 401, and an
// answer that the request itself is malformed (400, 413, 414, 431: the token is
// the only part of it that comes from the caller), refuse a request. A timeout,
// a 5xx or any other answer lets it through: the API behind the server checks the token on every call,
// so an outage of the issuer must not take this server down.

import (
	"context"
	"crypto/sha256"
	"io"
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
	verifyMaxEntries = 10000
	verifyMaxToken   = 4096 // tokens of Account are several times shorter; a longer one is refused by its proxy with 400
)

type verifiedToken struct {
	verdict tokenVerdict
	until   time.Time
}

// tokenVerifier asks the authorization server whether a token is alive.
// Only hashes of tokens are kept.
type tokenVerifier struct {
	url     string // an Account endpoint that answers 401 to a dead token
	enforce bool   // false: only report the verdict in the access log
	client  *http.Client
	now     func() time.Time

	mu    sync.Mutex
	known map[[sha256.Size]byte]verifiedToken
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
		now:   time.Now,
		known: map[[sha256.Size]byte]verifiedToken{},
	}
}

func (v *tokenVerifier) verify(ctx context.Context, token string) tokenVerdict {
	if len(token) > verifyMaxToken {
		return tokenInvalid
	}
	key := sha256.Sum256([]byte(token))
	v.mu.Lock()
	hit, ok := v.known[key]
	v.mu.Unlock()
	if ok && v.now().Before(hit.until) {
		return hit.verdict
	}

	verdict := v.ask(ctx, token)
	ttl := verifyValidTTL
	switch verdict {
	case tokenUnknown:
		return verdict
	case tokenInvalid:
		ttl = verifyInvalidTTL
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.known) >= verifyMaxEntries {
		v.known = map[[sha256.Size]byte]verifiedToken{}
	}
	v.known[key] = verifiedToken{verdict: verdict, until: v.now().Add(ttl)}
	return verdict
}

func (v *tokenVerifier) ask(ctx context.Context, token string) tokenVerdict {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.url, nil)
	if err != nil {
		return tokenUnknown
	}
	// Account knows its OAuth tokens under the Simulator scheme. With Bearer,
	// and on /oauth2/userinfo with either scheme, a live token gets 401 too.
	req.Header.Set("Authorization", "Simulator "+token)
	resp, err := v.client.Do(req)
	if err != nil {
		return tokenUnknown
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	switch resp.StatusCode {
	case http.StatusOK:
		return tokenValid
	case http.StatusUnauthorized, http.StatusBadRequest, http.StatusRequestEntityTooLarge,
		http.StatusRequestURITooLong, http.StatusRequestHeaderFieldsTooLarge:
		return tokenInvalid
	default:
		return tokenUnknown
	}
}
