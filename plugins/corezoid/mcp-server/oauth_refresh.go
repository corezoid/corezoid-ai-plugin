package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// The account service issues access tokens that live about an hour, together
// with a refresh token that lives for weeks. Everything here renews the first
// with the second, so the browser login is needed only when the sign-in itself
// has ended (the user signed out, or the refresh token expired).

const (
	// refreshSkew is how long before its expiry a token is renewed: a tool call
	// keeps the token it started with, and some (deploys, Git Call builds) run
	// for minutes.
	refreshSkew = 5 * time.Minute
	// refreshTimeout bounds the renewal, which a tool call waits for.
	refreshTimeout = 15 * time.Second
)

// errRefreshRejected is the account service saying that the refresh token is no
// longer good. Unlike a network error or a 5xx, retrying cannot help: the user
// has to log in again.
var errRefreshRejected = errors.New("the account service ended this session")

// refreshMu makes concurrent tool calls share one renewal. Another process may
// renew at the same time, which is harmless: the refresh token does not change
// when it is used, and access tokens issued earlier stay valid.
var refreshMu sync.Mutex

// rejectedRefreshToken is the last refresh token the account service refused,
// so a dead session costs one request and not one per tool call. Guarded by
// refreshMu.
var rejectedRefreshToken string

// lastRefreshErr is how the last renewal failed and when. A call that was
// waiting on refreshMu meanwhile takes this answer instead of waiting for an
// unreachable server once more. Guarded by refreshMu.
var (
	lastRefreshErr   error
	lastRefreshErrAt time.Time
)

// needsRefresh reports whether f's access token should be renewed now. A token
// with no known expiry was set by hand and is left alone.
func needsRefresh(f *Folder) bool {
	if f == nil || f.RefreshToken == "" {
		return false
	}
	if f.AccessToken == "" {
		return true
	}
	return !f.ExpiresAt.IsZero() && time.Now().Add(refreshSkew).After(f.ExpiresAt)
}

// refreshStoredToken renews the current Folder's access token when it has
// expired or is about to, and brings the in-memory token in line with the
// config file. A failure is returned for the caller to report only if no other
// credential is left: a token inside refreshSkew still works.
func refreshStoredToken(ctx context.Context) error {
	if hostedMode {
		return nil
	}
	var err error
	if needsRefresh(Current()) {
		err = refreshCurrentFolder(ctx)
	}
	// The stored token wins over the in-memory one: it may have been renewed
	// just now, renewed by another process, or have expired since it was loaded.
	if f := Current(); f != nil && f.AccessToken != "" {
		if _, inMemory, _, _, _ := authSnapshot(); inMemory != f.AccessToken || !f.ExpiresAt.IsZero() && time.Now().After(f.ExpiresAt) {
			syncGlobalsFromCurrent()
		}
	}
	return err
}

func refreshCurrentFolder(ctx context.Context) error {
	waitingSince := time.Now()
	refreshMu.Lock()
	defer refreshMu.Unlock()

	f := Current()
	if !needsRefresh(f) {
		return nil // renewed while this call was waiting
	}
	if f.RefreshToken == rejectedRefreshToken {
		return errRefreshRejected
	}
	if lastRefreshErr != nil && lastRefreshErrAt.After(waitingSince) {
		return lastRefreshErr
	}

	// account_url may come from COREZOID_ACCOUNT_URL, which login does not store
	account := applyEnvFallback(f).AccountURL
	if account == "" {
		return errors.New("account_url is not set")
	}
	res, err := requestTokenRefresh(ctx, account, f.RefreshToken)
	if err == nil {
		err = storeRefreshedToken(f.RefreshToken, res)
	}
	lastRefreshErr, lastRefreshErrAt = err, time.Now()
	if err != nil {
		if errors.Is(err, errRefreshRejected) {
			rejectedRefreshToken = f.RefreshToken
		}
		logger.Warn("token refresh failed: %v", err)
		return err
	}
	logger.Info("access token renewed, expires %s", res.ExpiresAt.Format(time.RFC3339))
	return nil
}

// storeRefreshedToken saves res on the current Folder, unless the Folder was
// removed or logged in anew while the request was in flight: usedRefreshToken
// tells whether it still holds the session that was renewed.
func storeRefreshedToken(usedRefreshToken string, res *PKCEResult) error {
	cwd := resolveWorkDir()
	return withConfigLock(func(path string) error {
		c, err := LoadConfig()
		if err != nil {
			return err
		}
		idx := matchFolder(c.Folders, cwd)
		if idx < 0 || c.Folders[idx].RefreshToken != usedRefreshToken {
			return nil
		}
		f := &c.Folders[idx]
		f.AccessToken = res.AccessToken
		f.ExpiresAt = res.ExpiresAt
		if res.RefreshToken != "" {
			f.RefreshToken = res.RefreshToken
		}
		return writeConfigAtomically(path, c)
	})
}

// requestTokenRefresh exchanges refreshToken for a new access token at the
// account service that issued it. Errors never carry the response body, which
// may hold tokens.
func requestTokenRefresh(ctx context.Context, accountURL, refreshToken string) (*PKCEResult, error) {
	clientID := oauthClientID
	if clientID == "" { // CLI mode does not set it
		clientID = oauthDefaultClientID
	}
	accountURL = strings.TrimRight(accountURL, "/")
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {clientID},
		"refresh_token": {refreshToken},
	}
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, accountURL+"/oauth2/token", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("build the token refresh request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	setCorezoidOrigin(req, accountURL)
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("token refresh request: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read the token refresh response: %w", err)
	}

	var tokenResp map[string]interface{}
	jsonErr := json.Unmarshal(body, &tokenResp)
	if code, _ := tokenResp["error"].(string); code == "invalid_grant" {
		return nil, errRefreshRejected
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("token refresh: %s answered HTTP %d", accountURL, resp.StatusCode)
	}
	if jsonErr != nil {
		return nil, fmt.Errorf("token refresh: %s answered with something other than JSON", accountURL)
	}
	res := tokenResult(tokenResp)
	if res.AccessToken == "" {
		return nil, fmt.Errorf("token refresh: no token in the response of %s", accountURL)
	}
	return res, nil
}

// tokenResult reads the tokens of a /oauth2/token response; AccessToken is empty
// when there is none.
func tokenResult(tokenResp map[string]interface{}) *PKCEResult {
	res := &PKCEResult{}
	// Corezoid and Simulator share account.corezoid.com — token field is simulator_token.
	// Fall back to standard access_token if absent.
	if t, _ := tokenResp["simulator_token"].(string); t != "" {
		res.AccessToken = t
	} else {
		res.AccessToken, _ = tokenResp["access_token"].(string)
	}
	res.RefreshToken, _ = tokenResp["refresh_token"].(string)
	res.ExpiresAt = issuedTokenExpiry(res.AccessToken)
	return res
}

// issuedTokenExpiry is when a JWT received just now expires by this machine's
// clock: now plus the lifetime the token states (exp - iat). Taking exp as is
// would let a clock that runs behind keep using a token the server already
// refuses. Without iat it is exp; without exp, the zero time.
func issuedTokenExpiry(token string) time.Time {
	exp := parseJWTExpiry(token)
	parts := strings.Split(token, ".")
	if exp.IsZero() || len(parts) != 3 {
		return exp
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return exp
	}
	var claims struct {
		Iat float64 `json:"iat"`
	}
	if json.Unmarshal(payload, &claims) != nil || claims.Iat <= 0 {
		return exp
	}
	return time.Now().Add(exp.Sub(time.Unix(int64(claims.Iat), 0))).Truncate(time.Second)
}
