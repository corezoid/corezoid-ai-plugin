package main

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"
)

// stubWSHostResolves makes only the given hosts resolve for the test.
func stubWSHostResolves(t *testing.T, hosts ...string) {
	t.Helper()
	orig := wsHostResolves
	t.Cleanup(func() { wsHostResolves = orig })
	known := map[string]bool{}
	for _, h := range hosts {
		known[h] = true
	}
	wsHostResolves = func(_ context.Context, host string) bool { return known[host] }
}

func TestGitCallWSURL(t *testing.T) {
	stubWSHostResolves(t, "ws.corezoid.com", "ws.eu.corezoid.com", "ws.corp-corezoid.example.org")
	configured := func() string { return "wss://configured.example.com/api/1/sock_json" }

	// COREZOID_WS_URL override wins, even over ws_url from the config.
	t.Setenv("COREZOID_WS_URL", "wss://custom.example.com/api/1/sock_json")
	if got := resolveGitCallWSTarget(nil, configured, "https://admin.corezoid.com").url; got != "wss://custom.example.com/api/1/sock_json" {
		t.Fatalf("override not honored: %q", got)
	}
	_ = os.Unsetenv("COREZOID_WS_URL")

	// ws_url from the config wins over the derived address.
	if got := resolveGitCallWSTarget(nil, configured, "https://admin.corezoid.com").url; got != "wss://configured.example.com/api/1/sock_json" {
		t.Fatalf("configured ws_url not honored: %q", got)
	}

	cases := map[string]string{
		"https://admin.corezoid.com":        "wss://ws.corezoid.com/api/1/sock_json",
		"https://admin.corezoid.com/":       "wss://ws.corezoid.com/api/1/sock_json",
		"https://admin.eu.corezoid.com":     "wss://ws.eu.corezoid.com/api/1/sock_json",
		"https://corp-corezoid.example.org": "wss://ws.corp-corezoid.example.org/api/1/sock_json",
		"":                                  "wss://ws.corezoid.com/api/1/sock_json",
	}
	for api, want := range cases {
		if got := resolveGitCallWSTarget(nil, nil, api).url; got != want {
			t.Errorf("resolveGitCallWSTarget(%q) = %q, want %q", api, got, want)
		}
	}
}

// TestGitCallWSURL_SelfHostedFallsBackToAPIHost reproduces issue #237: a
// self-hosted install has no ws.<domain> record, so the derived sibling host
// cannot be dialled. The API host itself must be used instead.
func TestGitCallWSURL_SelfHostedFallsBackToAPIHost(t *testing.T) {
	t.Setenv("COREZOID_WS_URL", "")
	stubWSHostResolves(t, "corezoid.corp.example", "admin.onprem.example")

	cases := map[string]string{
		"https://corezoid.corp.example":      "wss://corezoid.corp.example/api/1/sock_json",
		"https://admin.onprem.example":       "wss://admin.onprem.example/api/1/sock_json",
		"https://corezoid.corp.example:8443": "wss://corezoid.corp.example:8443/api/1/sock_json",
	}
	for api, want := range cases {
		if got := resolveGitCallWSTarget(nil, nil, api).url; got != want {
			t.Errorf("resolveGitCallWSTarget(%q) = %q, want %q", api, got, want)
		}
	}

	// Nothing resolves: keep the primary guess, and say so in the source.
	stubWSHostResolves(t)
	got := resolveGitCallWSTarget(nil, nil, "https://corezoid.corp.example")
	if got.url != "wss://ws.corezoid.corp.example/api/1/sock_json" || !strings.Contains(got.source, "did not resolve") {
		t.Errorf("unresolvable target = %+v", got)
	}
}

// TestBuildGitCallNode_DialErrorNamesAddressAndSetting: when the build socket
// cannot be reached the error must name the address used and the settings
// that override it, so the agent stops guessing (issue #237).
func TestBuildGitCallNode_DialErrorNamesAddressAndSetting(t *testing.T) {
	t.Setenv("COREZOID_WS_URL", "")
	v := &Executor{Ctx: context.Background(), APIUrl: "https://corezoid.corp.example"}
	target := gitCallWSTarget{url: "ws://127.0.0.1:1/api/1/sock_json", source: `derived from the API URL "https://corezoid.corp.example"`}
	err := v.buildGitCallNode(&target, gitCallBuild{nodeServerID: "n1", lang: "python"})
	if err == nil {
		t.Fatal("expected a dial error")
	}
	for _, want := range []string{"ws://127.0.0.1:1/api/1/sock_json", "derived from the API URL", `"ws_url"`, "~/.corezoid/config.json", "COREZOID_WS_URL",
		// The user sets it, not the model: the socket is sent the access token.
		"ask the user", "Do not edit that file yourself"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("dial error missing %q:\n%v", want, err)
		}
	}
}

// TestGitCallWSURL_WildcardDNSKeepsAPIHostAsFallback: under a wildcard DNS
// record ws.<host> resolves although nothing serves the socket there, so the
// API host must stay available for the dial. An address the user set must not
// be replaced by a guess.
func TestGitCallWSURL_WildcardDNSKeepsAPIHostAsFallback(t *testing.T) {
	t.Setenv("COREZOID_WS_URL", "")
	stubWSHostResolves(t, "ws.corezoid.corp.example", "corezoid.corp.example")

	got := resolveGitCallWSTarget(nil, nil, "https://corezoid.corp.example")
	if got.url != "wss://ws.corezoid.corp.example/api/1/sock_json" ||
		len(got.fallbacks) != 1 || got.fallbacks[0] != "wss://corezoid.corp.example/api/1/sock_json" {
		t.Errorf("target = %+v, want ws. host with the API host as fallback", got)
	}

	configured := func() string { return "wss://socket.corp.example/api/1/sock_json" }
	if got := resolveGitCallWSTarget(nil, configured, "https://corezoid.corp.example"); len(got.fallbacks) != 0 {
		t.Errorf("configured address has fallbacks: %+v", got)
	}
	t.Setenv("COREZOID_WS_URL", "wss://env.corp.example/api/1/sock_json")
	if got := resolveGitCallWSTarget(nil, nil, "https://corezoid.corp.example"); len(got.fallbacks) != 0 {
		t.Errorf("env address has fallbacks: %+v", got)
	}
}

// TestDialWS_FallsBack covers both ways a ws.<host> that resolves can fail: a
// certificate that does not cover it, and a server that refuses the upgrade.
func TestDialWS_FallsBack(t *testing.T) {
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, err := up.Upgrade(w, r, nil); err == nil {
			_ = c.Close()
		}
	}))
	defer good.Close()
	var hits atomic.Int32
	notFound := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer notFound.Close()
	badCert := httptest.NewUnstartedServer(http.NotFoundHandler())
	badCert.Config.ErrorLog = log.New(io.Discard, "", 0)
	badCert.StartTLS()
	defer badCert.Close()
	ws := func(s *httptest.Server) string { return "ws" + strings.TrimPrefix(s.URL, "http") }

	v := &Executor{Ctx: context.Background(), APIUrl: "https://corezoid.corp.example"}
	for name, bad := range map[string]*httptest.Server{"bad certificate": badCert, "no socket": notFound} {
		target := gitCallWSTarget{url: ws(bad), source: "derived", fallbacks: []string{ws(good)}}
		conn, err := v.dialWS(&target, "build")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		_ = conn.Close()
		if target.url != ws(good) || len(target.fallbacks) != 0 {
			t.Errorf("%s: target not narrowed to the working address: %+v", name, target)
		}
	}

	// The narrowed target does not dial the failed address again.
	target := gitCallWSTarget{url: ws(notFound), fallbacks: []string{ws(good)}}
	before := hits.Load()
	for i := 0; i < 2; i++ {
		conn, err := v.dialWS(&target, "build")
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.Close()
	}
	if n := hits.Load() - before; n != 1 {
		t.Errorf("failed address dialled %d times, want 1", n)
	}

	// All fail: the error names every address and the setting.
	target = gitCallWSTarget{url: ws(badCert), source: "derived", fallbacks: []string{ws(notFound)}}
	_, err := v.dialWS(&target, "build")
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, want := range []string{ws(badCert), ws(notFound), "404", `"ws_url"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error missing %q:\n%v", want, err)
		}
	}
}

// TestWSTarget_ReadsConfiguredWSURL checks ws_url is taken from the current
// workspace's config entry at use time.
func TestWSTarget_ReadsConfiguredWSURL(t *testing.T) {
	t.Setenv("COREZOID_WS_URL", "")
	home := t.TempDir()
	work := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("COREZOID_WORK_DIR", work)
	if err := UpdateCurrent(func(f *Folder) { f.WSURL = "wss://socket.corp.example/api/1/sock_json" }); err != nil {
		t.Fatalf("UpdateCurrent: %v", err)
	}
	v := &Executor{Ctx: context.Background(), APIUrl: "https://corezoid.corp.example"}
	got := v.wsTarget()
	if got.url != "wss://socket.corp.example/api/1/sock_json" || !strings.Contains(got.source, "ws_url") {
		t.Errorf("wsTarget = %+v, want the configured ws_url", got)
	}
}

func TestGitCallWSOrigin(t *testing.T) {
	if got := gitCallWSOrigin("https://admin.corezoid.com"); got != "https://admin.corezoid.com" {
		t.Errorf("origin = %q", got)
	}
	if got := gitCallWSOrigin(""); got != "https://admin.corezoid.com" {
		t.Errorf("fallback origin = %q", got)
	}
}

func TestParseGitCallBuildLog(t *testing.T) {
	cases := []struct {
		name       string
		frame      string
		wantStatus string
		wantMsg    string
	}{
		{"stdout", `{"request_proc":"ok","ops":[{"type":"monitor_show","obj":"git_call","obj_type":"function_build","obj_id":"x","log":{"type":"stdout","message":"Building"}}]}`, "stdout", "Building"},
		{"done", `{"request_proc":"ok","ops":[{"type":"monitor_show","obj":"git_call","obj_type":"function_build","obj_id":"x","log":{"type":"done"}}]}`, "done", ""},
		{"error", `{"ops":[{"obj_type":"function_build","log":{"type":"error","message":"boom"}}]}`, "error", "boom"},
		{"unrelated", `{"ops":[{"obj_type":"something_else","log":{"type":"done"}}]}`, "", ""},
		{"garbage", `not json`, "", ""},
		{"keepalive", `1`, "", ""},
	}
	for _, c := range cases {
		st, msg := parseGitCallBuildLog([]byte(c.frame))
		if st != c.wantStatus || msg != c.wantMsg {
			t.Errorf("%s: got (%q,%q), want (%q,%q)", c.name, st, msg, c.wantStatus, c.wantMsg)
		}
	}
}

func TestNewBuildID(t *testing.T) {
	re := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		id := newBuildID()
		if !re.MatchString(id) {
			t.Fatalf("not a UUIDv4: %q", id)
		}
		if seen[id] {
			t.Fatalf("duplicate build id: %q", id)
		}
		seen[id] = true
	}
}

func TestGitCallNeedsBuild(t *testing.T) {
	cases := map[string]bool{"js": true, "JS": true, "python": true, "golang": true, "php": true, "java": true, "": false}
	for lang, want := range cases {
		if got := (gitCallBuild{lang: lang}).needsBuild(); got != want {
			t.Errorf("needsBuild(lang=%q) = %v, want %v", lang, got, want)
		}
	}
}

func TestCollectGitCallBuilds(t *testing.T) {
	v := &Executor{NodeIDMap: map[string]NodeInfo{"local-1": {ServerID: "server-abc"}}}
	nodes := []interface{}{
		map[string]interface{}{
			"id": "local-1", "title": "parse",
			"condition": map[string]interface{}{"logics": []interface{}{
				map[string]interface{}{"type": "git_call", "lang": "python", "code": "def handle(d): return d", "repo": ""},
				map[string]interface{}{"type": "go", "to_node_id": "n2"},
			}},
		},
		// api_git alias, source in src, repo mode
		map[string]interface{}{
			"id": "local-2", "title": "fetch",
			"condition": map[string]interface{}{"logics": []interface{}{
				map[string]interface{}{"type": "api_git", "lang": "js", "src": "module.exports=(d)=>d", "repo": "https://x/y.git", "commit": "main"},
			}},
		},
		// non-git node ignored
		map[string]interface{}{"id": "local-3", "condition": map[string]interface{}{"logics": []interface{}{
			map[string]interface{}{"type": "api_code", "lang": "js", "src": "x"},
		}}},
	}
	got := v.collectGitCallBuilds(nodes)
	if len(got) != 2 {
		t.Fatalf("expected 2 git_call builds, got %d", len(got))
	}
	if got[0].nodeServerID != "server-abc" || got[0].lang != "python" || got[0].code == "" {
		t.Errorf("first build resolved wrong: %+v", got[0])
	}
	if !got[0].needsBuild() {
		t.Errorf("python must need build")
	}
	if got[1].nodeServerID != "local-2" { // no NodeIDMap entry -> falls back to local id
		t.Errorf("second build server id = %q, want fallback local-2", got[1].nodeServerID)
	}
	if !got[1].needsBuild() {
		t.Errorf("js must need a container build")
	}
	if got[1].repo != "https://x/y.git" || got[1].commit != "main" {
		t.Errorf("repo-mode fields lost: %+v", got[1])
	}
}

func TestFirstNonEmpty(t *testing.T) {
	if firstNonEmpty("", "", "z") != "z" {
		t.Error("want z")
	}
	if firstNonEmpty("a", "b") != "a" {
		t.Error("want a")
	}
	if firstNonEmpty("", "") != "" {
		t.Error("want empty")
	}
}

// TestFixStructSetsGitCallCodeError verifies fixStruct marks git_call/api_git
// logic as built (code_error:false) so Commit accepts the node, without
// clobbering an explicit value.
func TestFixStructSetsGitCallCodeError(t *testing.T) {
	in := `{"obj_type":1,"scheme":{"nodes":[{"id":"n1","obj_type":0,"condition":{"logics":[` +
		`{"type":"git_call","lang":"python","code":"x"},` +
		`{"type":"api_git","lang":"js","src":"y","code_error":true}` +
		`]}}]}}`
	out, _ := fixStruct(in, 0)

	var parsed struct {
		Scheme struct {
			Nodes []struct {
				Condition struct {
					Logics []map[string]interface{} `json:"logics"`
				} `json:"condition"`
			} `json:"nodes"`
		} `json:"scheme"`
	}
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatalf("fixStruct output is not valid JSON: %v\n%s", err, out)
	}
	logics := parsed.Scheme.Nodes[0].Condition.Logics
	byType := map[string]map[string]interface{}{}
	for _, l := range logics {
		if lt, ok := l["type"].(string); ok {
			byType[lt] = l
		}
	}
	if ce, ok := byType["git_call"]["code_error"]; !ok || ce != false {
		t.Errorf("git_call code_error should be false, got %v (present=%v)", ce, ok)
	}
	if ce := byType["api_git"]["code_error"]; ce != true {
		t.Errorf("explicit api_git code_error:true was clobbered, got %v", ce)
	}
}
