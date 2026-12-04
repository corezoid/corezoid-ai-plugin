package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// resetGlobals clears global auth state so tests don't interfere.
func resetGlobals(t *testing.T) {
	t.Helper()
	origAPIToken := apiToken
	origAPIURL := apiURL
	origWorkspaceID := workspaceID
	origStageID := stageID
	origCachedProjectID := cachedProjectID
	origProjectIDEnv, hadProjectIDEnv := os.LookupEnv("COREZOID_PROJECT_ID")
	apiToken = ""
	apiURL = ""
	workspaceID = ""
	stageID = 0
	cachedProjectID = 0
	os.Unsetenv("COREZOID_PROJECT_ID") //nolint:errcheck
	t.Cleanup(func() {
		apiToken = origAPIToken
		apiURL = origAPIURL
		workspaceID = origWorkspaceID
		stageID = origStageID
		cachedProjectID = origCachedProjectID
		if hadProjectIDEnv {
			os.Setenv("COREZOID_PROJECT_ID", origProjectIDEnv) //nolint:errcheck
		} else {
			os.Unsetenv("COREZOID_PROJECT_ID") //nolint:errcheck
		}
	})
}

// ---- Unknown tool ----------------------------------------------------------

func TestHandleToolCall_UnknownTool(t *testing.T) {
	// Unknown tool hits ensureAuth first when no credentials — still an error.
	result, isErr := handleToolCall(context.Background(), "nonexistent-tool-xyz", map[string]interface{}{})
	if !isErr {
		t.Error("expected isError=true for unknown tool")
	}
	_ = result
}

// ---- lint-process ----------------------------------------------------------

func TestHandleToolCall_LintProcess_MissingArg(t *testing.T) {
	// No process_path arg and no .conv.json in current dir.
	dir := t.TempDir()
	orig, _ := os.Getwd()
	os.Chdir(dir)                        //nolint:errcheck
	t.Cleanup(func() { os.Chdir(orig) }) //nolint:errcheck

	result, isErr := handleToolCall(context.Background(), "lint-process", map[string]interface{}{})
	if !isErr {
		t.Error("expected isError=true when no .conv.json present")
	}
	_ = result
}

func TestHandleToolCall_LintProcess_ValidFile(t *testing.T) {
	// Path-traversal hardening rejects absolute paths, so feed the lint via
	// a project-relative form. The sample lives at samples/valid_process.json
	// relative to this package's directory, which is also the test cwd.
	samplePath := filepath.Join("samples", "valid_process.json")
	if _, err := os.Stat(samplePath); err != nil {
		t.Skip("valid_process.json not found")
	}
	result, isErr := handleToolCall(context.Background(), "lint-process", map[string]interface{}{
		"process_path": samplePath,
	})
	if isErr {
		t.Errorf("expected success for valid process, got error: %q", result)
	}
}

// ---- push-process ----------------------------------------------------------

func TestHandleToolCall_PushProcess_MissingFile(t *testing.T) {
	resetGlobals(t)
	// Supply a non-existent path with valid filename format.
	result, isErr := handleToolCall(context.Background(), "push-process", map[string]interface{}{
		"process_path": "/nonexistent/99_process.conv.json",
	})
	if !isErr {
		t.Error("expected isError=true for missing file")
	}
	_ = result
}

func TestHandleToolCall_PushProcess_BadFilename(t *testing.T) {
	resetGlobals(t)
	dir := t.TempDir()
	// File with no numeric prefix.
	p := filepath.Join(dir, "noid_process.conv.json")
	os.WriteFile(p, []byte(`{"scheme":{"nodes":[]}}`), 0644) //nolint:errcheck

	// Auth check fires before filename validation when credentials are missing.
	result, isErr := handleToolCall(context.Background(), "push-process", map[string]interface{}{
		"process_path": p,
	})
	if !isErr {
		t.Error("expected isError=true for filename without ID prefix")
	}
	_ = result
}

func TestHandlePushProcess_BlocksRpcReplyMismatch(t *testing.T) {
	resetGlobals(t)

	sample, err := os.ReadFile(filepath.Join("samples", "api_rpc_reply_mismatch.json"))
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	p := filepath.Join(dir, "123_rpc_reply_mismatch.conv.json")
	if err := os.WriteFile(p, sample, 0644); err != nil {
		t.Fatal(err)
	}

	orig, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(orig) }) //nolint:errcheck

	result, isErr := handlePushProcess(context.Background(), map[string]interface{}{
		"process_path": filepath.Base(p),
	})
	if !isErr {
		t.Fatalf("expected push-process to block RpcReplyMismatches, got success: %q", result)
	}
	for _, want := range []string{
		"Push blocked: lint found",
		"API_RPC_REPLY MISMATCHES",
		`res_data key "status" has no matching res_data_type entry`,
	} {
		if !strings.Contains(result, want) {
			t.Fatalf("expected result to contain %q, got:\n%s", want, result)
		}
	}
}

func TestHandlePushProcess_GitCallAdvisoryDoesNotBlock(t *testing.T) {
	resetGlobals(t)
	p := writeGitConv(t, "git_call")

	orig, _ := os.Getwd()
	if err := os.Chdir(filepath.Dir(p)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(orig) }) //nolint:errcheck

	calls := 0
	srv, _ := mockAPIServer(t, func(ops []map[string]interface{}) interface{} {
		op := ops[0]
		typ, _ := op["type"].(string)
		obj, _ := op["obj"].(string)
		// The fixture is a created-but-never-deployed conv. Saying so keeps this
		// test on the gate it is about: with no committed version and no nodes
		// there is nothing for the baseline or snapshot gates to protect, so
		// neither fires and neither needs a waiver here.
		if typ == "list" && obj == "conv" {
			return wrapOp(map[string]interface{}{
				"proc":    "ok",
				"obj_id":  float64(123),
				"commits": map[string]interface{}{"version": float64(0)},
				"list":    []interface{}{},
			})
		}
		calls++
		return wrapOp(map[string]interface{}{
			"proc":        "error",
			"description": "reached API after git_call advisory",
		})
	})
	setProjectAuth(t, srv.URL)

	result, isErr := handlePushProcess(context.Background(), map[string]interface{}{
		"process_path": filepath.Base(p),
	})
	if !isErr {
		t.Fatalf("expected the downstream mock API error, got success: %q", result)
	}
	if calls == 0 {
		t.Fatalf("git_call advisory blocked before the API was called; result:\n%s", result)
	}
	if strings.Contains(result, "Push blocked: lint found") {
		t.Fatalf("git_call must remain advisory-only without force=true; result:\n%s", result)
	}
	if !strings.Contains(result, "reached API after git_call advisory") {
		t.Fatalf("expected downstream API marker, got:\n%s", result)
	}
}

func TestHandlePushProcess_BlocksActiveStubMode(t *testing.T) {
	resetGlobals(t)

	sample, err := os.ReadFile(filepath.Join("samples", "stubbed_api_rpc.json"))
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	p := filepath.Join(dir, "123_stubbed.conv.json")
	if err := os.WriteFile(p, sample, 0644); err != nil {
		t.Fatal(err)
	}

	orig, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(orig) }) //nolint:errcheck

	result, isErr := handlePushProcess(context.Background(), map[string]interface{}{
		"process_path": filepath.Base(p),
		"force":        true,
	})
	if !isErr {
		t.Fatalf("expected push-process to block active Stub Mode, got success: %q", result)
	}
	for _, want := range []string{
		"Push blocked: active Stub Mode found",
		"allow_active_stub_mode=true",
		"target stage is unknown",
		"ACTIVE STUB MODE NODES",
		"bypasses the real called process",
	} {
		if !strings.Contains(result, want) {
			t.Fatalf("expected result to contain %q, got:\n%s", want, result)
		}
	}
}

func TestHandlePushProcess_BlocksActiveStubModeOnImmutableStage(t *testing.T) {
	resetGlobals(t)
	stageID = 999

	sample, err := os.ReadFile(filepath.Join("samples", "stubbed_api_rpc.json"))
	if err != nil {
		t.Fatal(err)
	}
	sample = []byte(strings.Replace(string(sample), `"parent_id": 1`, `"parent_id": 321`, 1))

	dir := t.TempDir()
	p := filepath.Join(dir, "123_stubbed.conv.json")
	if err := os.WriteFile(p, sample, 0644); err != nil {
		t.Fatal(err)
	}

	orig, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(orig) }) //nolint:errcheck

	calls := 0
	srv, _ := mockAPIServer(t, func(ops []map[string]interface{}) interface{} {
		calls++
		if len(ops) != 1 {
			t.Fatalf("expected one op per call, got %#v", ops)
		}
		op := ops[0]
		if op["type"] != "show" {
			t.Fatalf("expected only read-only show calls before Stub block, got %#v", op)
		}
		switch op["obj"] {
		case "folder":
			if id, _ := op["obj_id"].(float64); int(id) != 321 {
				t.Fatalf("expected policy to resolve stage from process parent_id 321, got show folder op %#v", op)
			}
			return wrapOp(map[string]interface{}{
				"proc":            "ok",
				"obj_id":          float64(321),
				"obj_type":        float64(0),
				"parent_obj_id":   float64(654),
				"parent_obj_type": "project",
			})
		case "stage":
			if id, _ := op["obj_id"].(float64); int(id) != 321 {
				t.Fatalf("expected stageInfo for parent stage 321, got %#v", op)
			}
			return wrapOp(map[string]interface{}{
				"proc":       "ok",
				"immutable":  true,
				"title":      "production",
				"short_name": "prod",
			})
		default:
			t.Fatalf("expected show folder or show stage, got %#v", op)
		}
		return wrapOp(map[string]interface{}{"proc": "error", "description": "unexpected op"})
	})
	setProjectAuth(t, srv.URL)

	result, isErr := handlePushProcess(context.Background(), map[string]interface{}{
		"process_path": filepath.Base(p),
	})
	if !isErr {
		t.Fatalf("expected push-process to block active Stub Mode on immutable stage, got success: %q", result)
	}
	if calls != 2 {
		t.Fatalf("expected two read-only stage policy calls and no deploy mutations, got %d calls", calls)
	}
	for _, want := range []string{
		"Push blocked: active Stub Mode found",
		"stage 321",
		"immutable/read-only",
		"allow_active_stub_mode=true",
	} {
		if !strings.Contains(result, want) {
			t.Fatalf("expected result to contain %q, got:\n%s", want, result)
		}
	}
}

func TestHandlePushProcess_WarnsOnlyForDevelopStageStubMode(t *testing.T) {
	resetGlobals(t)
	stageID = 999

	sample, err := os.ReadFile(filepath.Join("samples", "stubbed_api_rpc.json"))
	if err != nil {
		t.Fatal(err)
	}
	sample = []byte(strings.Replace(string(sample), `"parent_id": 1`, `"parent_id": 321`, 1))

	dir := t.TempDir()
	p := filepath.Join(dir, "123_stubbed.conv.json")
	if err := os.WriteFile(p, sample, 0644); err != nil {
		t.Fatal(err)
	}

	orig, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(orig) }) //nolint:errcheck

	calls := 0
	srv, _ := mockAPIServer(t, func(ops []map[string]interface{}) interface{} {
		calls++
		if len(ops) == 1 && ops[0]["type"] == "show" && ops[0]["obj"] == "folder" {
			if id, _ := ops[0]["obj_id"].(float64); int(id) != 321 {
				return wrapOp(map[string]interface{}{"proc": "error", "description": "stopped after Stub warning"})
			}
			return wrapOp(map[string]interface{}{
				"proc":            "ok",
				"obj_id":          float64(321),
				"obj_type":        float64(0),
				"parent_obj_id":   float64(654),
				"parent_obj_type": "project",
			})
		}
		if len(ops) == 1 && ops[0]["type"] == "show" && ops[0]["obj"] == "stage" {
			return wrapOp(map[string]interface{}{
				"proc":       "ok",
				"immutable":  false,
				"title":      "develop",
				"short_name": "dev",
			})
		}
		return wrapOp(map[string]interface{}{"proc": "error", "description": "stopped after Stub warning"})
	})
	setProjectAuth(t, srv.URL)

	result, isErr := handlePushProcess(context.Background(), map[string]interface{}{
		"process_path": filepath.Base(p),
		// This test is about the Stub Mode gate. Its fixture was never pulled and
		// its mock cannot resolve a project id, so both safety waivers are needed
		// to reach that gate. allow_no_snapshot is only honoured here because the
		// target resolves to mutable stage 321 ("develop") — see
		// TestHandlePushProcess_NoSnapshotWaiverRefusedOnUnresolvedStage.
		"adopt_existing":    true,
		"allow_no_snapshot": true,
	})
	if !isErr {
		t.Fatalf("expected downstream deploy error from mock API, got success: %q", result)
	}
	if calls < 3 {
		t.Fatalf("expected push-process to continue past Stub warning, got %d API call(s); result:\n%s", calls, result)
	}
	if strings.Contains(result, "Push blocked: active Stub Mode found") {
		t.Fatalf("develop stage should not return the Stub block message, got:\n%s", result)
	}
	if !strings.Contains(result, "stopped after Stub warning") {
		t.Fatalf("expected downstream mock API error, got:\n%s", result)
	}
}

func TestStageNameLooksProduction(t *testing.T) {
	for _, tc := range []struct {
		title     string
		shortName string
		want      bool
	}{
		{title: "production", shortName: "p", want: true},
		{title: "Release", shortName: "prod", want: true},
		{title: "prod old", shortName: "p-old", want: true},
		{title: "production mirror", shortName: "mirror", want: true},
		{title: "pre production", shortName: "pre", want: true},
		{title: "Product sandbox", shortName: "dev", want: false},
		{title: "develop", shortName: "dev", want: false},
	} {
		if got := stageNameLooksProduction(tc.title, tc.shortName); got != tc.want {
			t.Fatalf("stageNameLooksProduction(%q, %q) = %v, want %v", tc.title, tc.shortName, got, tc.want)
		}
	}
}

func TestResolveStageAndProjectFromFolder_WalksToStageRoot(t *testing.T) {
	resetGlobals(t)

	var seen []int
	srv, e := mockAPIServer(t, func(ops []map[string]interface{}) interface{} {
		if len(ops) != 1 || ops[0]["type"] != "show" || ops[0]["obj"] != "folder" {
			t.Fatalf("expected show folder, got %#v", ops)
		}
		id, _ := ops[0]["obj_id"].(float64)
		seen = append(seen, int(id))
		switch int(id) {
		case 111:
			return wrapOp(map[string]interface{}{
				"proc":            "ok",
				"obj_id":          float64(111),
				"obj_type":        float64(0),
				"parent_obj_id":   float64(222),
				"parent_obj_type": "folder",
			})
		case 222:
			return wrapOp(map[string]interface{}{
				"proc":            "ok",
				"obj_id":          float64(222),
				"obj_type":        float64(0),
				"parent_obj_id":   float64(333),
				"parent_obj_type": "project",
			})
		default:
			return wrapOp(map[string]interface{}{"proc": "error", "description": "unexpected folder"})
		}
	})
	e.APIUrl = srv.URL
	e.WorkspaceID = "i260836082"
	e.Token = "test-token"

	stage, project, err := resolveStageAndProjectFromFolder(e, 111)
	if err != nil {
		t.Fatalf("resolveStageAndProjectFromFolder: %v", err)
	}
	if stage != 222 || project != 333 {
		t.Fatalf("resolved stage/project = %d/%d, want 222/333", stage, project)
	}
	if strings.Join([]string{strconv.Itoa(seen[0]), strconv.Itoa(seen[1])}, ",") != "111,222" {
		t.Fatalf("unexpected folder walk: %+v", seen)
	}
}

func TestHandlePushProcess_AllowStubModeContinuesPastStubGate(t *testing.T) {
	resetGlobals(t)

	sample, err := os.ReadFile(filepath.Join("samples", "stubbed_api_rpc.json"))
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	p := filepath.Join(dir, "123_stubbed.conv.json")
	if err := os.WriteFile(p, sample, 0644); err != nil {
		t.Fatal(err)
	}

	orig, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(orig) }) //nolint:errcheck

	calls := 0
	srv, _ := mockAPIServer(t, func(ops []map[string]interface{}) interface{} {
		calls++
		return wrapOp(map[string]interface{}{"proc": "error", "description": "stopped after stub gate"})
	})
	setProjectAuth(t, srv.URL)

	result, isErr := handlePushProcess(context.Background(), map[string]interface{}{
		"process_path":           filepath.Base(p),
		"allow_active_stub_mode": true,
		// See the note on the other push tests: this one is about the Stub Mode
		// waiver, and its fixture has no pull baseline.
		"adopt_existing": true,
	})
	if !isErr {
		t.Fatalf("expected downstream deploy error from mock API, got success: %q", result)
	}
	if calls == 0 {
		t.Fatalf("expected push-process to continue to API after allow_active_stub_mode=true; result:\n%s", result)
	}
	if strings.Contains(result, "Push blocked: active Stub Mode found") {
		t.Fatalf("allow_active_stub_mode=true should not return the Stub block message, got:\n%s", result)
	}
	if !strings.Contains(result, "stopped after stub gate") {
		t.Fatalf("expected downstream mock API error, got:\n%s", result)
	}
}

func TestPushProcessToolSchema_DocumentsStubModeConfirmation(t *testing.T) {
	var pushTool *mcpTool
	for i := range toolRegistry {
		if toolRegistry[i].Name == "push-process" {
			pushTool = &toolRegistry[i]
			break
		}
	}
	if pushTool == nil {
		t.Fatal("push-process tool not found")
	}
	if !strings.Contains(pushTool.Description, "allow_active_stub_mode=true") {
		t.Fatalf("expected push-process description to mention allow_active_stub_mode=true, got:\n%s", pushTool.Description)
	}

	inputSchema, ok := pushTool.InputSchema.(map[string]interface{})
	if !ok {
		t.Fatalf("unexpected push-process input schema: %#v", pushTool.InputSchema)
	}
	schema, ok := inputSchema["properties"].(map[string]interface{})
	if !ok {
		t.Fatalf("unexpected push-process input schema: %#v", pushTool.InputSchema)
	}
	rawAllow, ok := schema["allow_active_stub_mode"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected allow_active_stub_mode property in push-process schema, got %#v", schema)
	}
	desc, _ := rawAllow["description"].(string)
	for _, want := range []string{"Stub Mode", "obj_type:4", "temporary mock replies"} {
		if !strings.Contains(desc, want) {
			t.Fatalf("expected allow_active_stub_mode description to contain %q, got:\n%s", want, desc)
		}
	}
}

// ---- pull-process ----------------------------------------------------------

func TestHandlePullProcessCapturesBaselineBeforeExport(t *testing.T) {
	resetGlobals(t)
	dir := t.TempDir()
	orig, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(orig) })

	var calls []string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			calls = append(calls, "download-file")
			_, _ = w.Write([]byte(`[{"obj_id":42,"parent_id":0,"title":"Wire","scheme":{"nodes":[{"id":"aaaaaaaaaaaaaaaaaaaaaaaa","obj_type":1,"condition":{"logics":[],"semaphors":[]}}]}}]`))
			return
		}
		var body struct {
			Ops []map[string]interface{} `json:"ops"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/json") {
			calls = append(calls, "baseline-metadata")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"request_proc": "ok",
				"ops": []interface{}{map[string]interface{}{
					"proc": "ok", "change_time": float64(100), "last_confirmed_version": float64(10),
				}},
			})
			return
		}
		calls = append(calls, "export-request")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"request_proc": "ok",
			"ops": []interface{}{map[string]interface{}{
				"proc": "ok", "download_url": srv.URL + "/file",
			}},
		})
	}))
	t.Cleanup(srv.Close)

	apiURL = srv.URL
	apiToken = "test-token"
	workspaceID = "test-workspace"
	stageID = 0

	result, isErr := handlePullProcess(context.Background(), map[string]interface{}{"process_id": float64(42)})
	if isErr {
		t.Fatalf("pull-process failed: %s", result)
	}
	wantCalls := []string{"baseline-metadata", "export-request", "download-file"}
	if strings.Join(calls, ",") != strings.Join(wantCalls, ",") {
		t.Fatalf("wire order = %v, want %v", calls, wantCalls)
	}
	base, ok, err := lookupBaseline(dir, 42)
	if err != nil || !ok || base.ChangeTime != 100 || base.Version != 10 {
		t.Fatalf("recorded baseline = %+v ok=%v err=%v", base, ok, err)
	}
}

func TestHandleToolCall_PullProcess_MissingArg(t *testing.T) {
	resetGlobals(t)
	result, isErr := handleToolCall(context.Background(), "pull-process", map[string]interface{}{})
	if !isErr {
		t.Error("expected isError=true when process_id missing")
	}
	_ = result
}

// ---- pull-folder -----------------------------------------------------------

func TestHandleToolCall_PullFolder_MissingArg(t *testing.T) {
	resetGlobals(t)
	result, isErr := handleToolCall(context.Background(), "pull-folder", map[string]interface{}{})
	if !isErr {
		t.Error("expected isError=true when folder_id missing")
	}
	_ = result
}

// After login the model calls pull-folder with no arguments to re-pull the
// selected stage (issue #212); the schema must not reject that call and the
// handler must resolve it to the stage, while an explicit 0 still means the
// workspace root.
func TestPullFolder_FolderIDDefaultsToSelectedStage(t *testing.T) {
	resetGlobals(t)
	if toolRequiresArg("pull-folder", "folder_id") {
		t.Error("pull-folder schema must not require folder_id")
	}
	_, err := pullFolderID(map[string]interface{}{})
	if err == nil || !strings.Contains(err.Error(), "folder_id=0") || !strings.Contains(err.Error(), "stage_id") {
		t.Errorf("no stage selected: error should name both options (stage_id, folder_id=0), got: %v", err)
	}
	stageID = 4242
	if got, err := pullFolderID(map[string]interface{}{}); err != nil || got != 4242 {
		t.Errorf("omitted folder_id: got (%d, %v), want (4242, nil)", got, err)
	}
	if got, err := pullFolderID(map[string]interface{}{"folder_id": float64(0)}); err != nil || got != 0 {
		t.Errorf("explicit folder_id=0: got (%d, %v), want (0, nil)", got, err)
	}
	if got, err := pullFolderID(map[string]interface{}{"folder_id": float64(7)}); err != nil || got != 7 {
		t.Errorf("explicit folder_id=7: got (%d, %v), want (7, nil)", got, err)
	}
}

// ---- create-folder ---------------------------------------------------------

func TestHandleToolCall_CreateFolder_MissingArg(t *testing.T) {
	resetGlobals(t)
	result, isErr := handleToolCall(context.Background(), "create-folder", map[string]interface{}{})
	if !isErr {
		t.Error("expected isError=true when folder_name missing")
	}
	_ = result
}

func TestHandleToolCall_CreateFolder_NoFolderFile(t *testing.T) {
	resetGlobals(t)
	dir := t.TempDir()
	result, isErr := handleToolCall(context.Background(), "create-folder", map[string]interface{}{
		"parent_path": dir,
		"folder_name": "test",
	})
	if !isErr {
		t.Error("expected isError=true when no folder.json in dir")
	}
	_ = result
}

// ---- create-process --------------------------------------------------------

func TestHandleToolCall_CreateProcess_NoFolderFile(t *testing.T) {
	resetGlobals(t)
	dir := t.TempDir()
	result, isErr := handleToolCall(context.Background(), "create-process", map[string]interface{}{
		"folder_path":  dir,
		"process_name": "test-process",
	})
	if !isErr {
		t.Error("expected isError=true when no folder.json in dir")
	}
	_ = result
}

// ---- create-variable -------------------------------------------------------

func TestHandleToolCall_CreateVariable_MissingArg(t *testing.T) {
	resetGlobals(t)
	result, isErr := handleToolCall(context.Background(), "create-variable", map[string]interface{}{})
	if !isErr {
		t.Error("expected isError=true when stage_id missing")
	}
	_ = result
}

// ---- create-alias ----------------------------------------------------------

func TestHandleToolCall_CreateAlias_NoStageID(t *testing.T) {
	resetGlobals(t)
	dir := t.TempDir()
	p := filepath.Join(dir, "123_proc.conv.json")
	os.WriteFile(p, []byte(`{}`), 0644) //nolint:errcheck

	result, isErr := handleToolCall(context.Background(), "create-alias", map[string]interface{}{
		"process_path": p,
		"short_name":   "my-alias",
	})
	if !isErr {
		t.Error("expected isError=true when stageID is 0 or no credentials")
	}
	_ = result
}

func TestHandleToolCall_CreateAlias_BadFilename(t *testing.T) {
	resetGlobals(t)
	dir := t.TempDir()
	p := filepath.Join(dir, "noprefix.conv.json")
	os.WriteFile(p, []byte(`{}`), 0644) //nolint:errcheck

	result, isErr := handleToolCall(context.Background(), "create-alias", map[string]interface{}{
		"process_path": p,
		"short_name":   "alias",
	})
	if !isErr {
		t.Error("expected isError=true for bad filename")
	}
	_ = result
}

// TestHandleToolCall_CreateAlias_StageMismatchHint verifies that when the
// server returns "Object is not in stage" (the exact failure mode from
// issue #26), the tool surfaces a hint pointing the user at pull-process so
// the file's parent_id gets refreshed. stage_id is no longer an accepted
// argument — the LLM never supplies it — so the fallback path (marker's
// stage_id) is what triggers the mismatch here.
func TestHandleToolCall_CreateAlias_StageMismatchHint(t *testing.T) {
	resetGlobals(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Fail every op with the exact server phrase we want to detect.
		json.NewEncoder(w).Encode(map[string]interface{}{ //nolint:errcheck
			"request_proc": "ok",
			"ops": []interface{}{map[string]interface{}{
				"proc":        "error",
				"description": "Object is not in stage",
			}},
		})
	}))
	t.Cleanup(srv.Close)

	origAccount := accountURL
	accountURL = srv.URL
	t.Cleanup(func() { accountURL = origAccount })

	apiURL = srv.URL
	apiToken = "test-token"
	workspaceID = "1"
	stageID = 9026 // frozen (wrong) env stage — the bug from the issue

	dir := t.TempDir()
	orig, _ := os.Getwd()
	os.Chdir(dir)                        //nolint:errcheck
	t.Cleanup(func() { os.Chdir(orig) }) //nolint:errcheck

	p := filepath.Join(dir, "123_proc.conv.json")
	os.WriteFile(p, []byte(`{"obj_id":123}`), 0644) //nolint:errcheck

	result, isErr := handleToolCall(context.Background(), "create-alias", map[string]interface{}{
		"process_path": "123_proc.conv.json",
		"short_name":   "my-alias",
	})
	if !isErr {
		t.Fatalf("expected isError=true when server rejects with 'Object is not in stage', got %q", result)
	}
	if !strings.Contains(result, "Object is not in stage") {
		t.Errorf("expected server error to be surfaced, got %q", result)
	}
	if !strings.Contains(result, "stage 9026") {
		t.Errorf("expected hint mentioning the stage the tool attempted (9026), got %q", result)
	}
	if !strings.Contains(result, "Pull-process this file again") {
		t.Errorf("expected pull-process remediation hint, got %q", result)
	}
}

// TestHandleToolCall_CreateAlias_UsesParentIDFromFile verifies that the tool
// walks the process's parent_id chain (via ShowFolder) to find the correct
// stage instead of blindly using COREZOID_STAGE_ID. This is the core fix for
// issue #26.
func TestHandleToolCall_CreateAlias_UsesParentIDFromFile(t *testing.T) {
	resetGlobals(t)

	// Mock server that answers ShowFolder + create_alias flows.
	// parent_id 555 → stage 10605 (obj_type 3), and create_alias returns ok
	// only when stage_id in the payload is 10605.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Ops []map[string]interface{} `json:"ops"`
		}
		json.NewDecoder(r.Body).Decode(&body) //nolint:errcheck
		w.Header().Set("Content-Type", "application/json")

		opsOut := make([]interface{}, 0, len(body.Ops))
		for _, op := range body.Ops {
			switch op["obj"] {
			case "folder":
				id, _ := op["obj_id"].(float64)
				switch int(id) {
				case 555: // subfolder → parent = stage
					opsOut = append(opsOut, map[string]interface{}{
						"proc":            "ok",
						"obj_id":          float64(555),
						"obj_type":        float64(0),
						"parent_obj_id":   float64(10605),
						"parent_obj_type": "folder",
					})
				case 10605: // the correct stage
					opsOut = append(opsOut, map[string]interface{}{
						"proc":            "ok",
						"obj_id":          float64(10605),
						"obj_type":        float64(3),
						"parent_obj_id":   float64(7000),
						"parent_obj_type": "project",
					})
				default:
					// GetProjectIDByStageID walk (called by CreateAlias) also lands here.
					opsOut = append(opsOut, map[string]interface{}{
						"proc":            "ok",
						"obj_id":          id,
						"obj_type":        float64(3),
						"parent_obj_id":   float64(7000),
						"parent_obj_type": "project",
					})
				}
			case "alias":
				// Reject if the request tries to create in the wrong stage.
				stage, _ := op["stage_id"].(float64)
				if int(stage) != 10605 {
					opsOut = append(opsOut, map[string]interface{}{
						"proc":        "error",
						"description": "Object is not in stage",
					})
					continue
				}
				opsOut = append(opsOut, map[string]interface{}{
					"proc":   "ok",
					"obj_id": float64(9999),
				})
			default:
				opsOut = append(opsOut, map[string]interface{}{"proc": "ok"})
			}
		}
		json.NewEncoder(w).Encode(map[string]interface{}{ //nolint:errcheck
			"request_proc": "ok",
			"ops":          opsOut,
		})
	}))
	t.Cleanup(srv.Close)

	origAccount := accountURL
	accountURL = srv.URL
	t.Cleanup(func() { accountURL = origAccount })

	apiURL = srv.URL
	apiToken = "test-token"
	workspaceID = "1"
	stageID = 9026 // wrong env stage — the frozen value from the issue

	dir := t.TempDir()
	orig, _ := os.Getwd()
	os.Chdir(dir)                        //nolint:errcheck
	t.Cleanup(func() { os.Chdir(orig) }) //nolint:errcheck

	// parent_id 555 → stage 10605 (per the mock).
	p := filepath.Join(dir, "123_proc.conv.json")
	os.WriteFile(p, []byte(`{"obj_id":123,"parent_id":555}`), 0644) //nolint:errcheck

	result, isErr := handleToolCall(context.Background(), "create-alias", map[string]interface{}{
		"process_path": "123_proc.conv.json",
		"short_name":   "my-alias",
	})
	if isErr {
		t.Fatalf("expected success; alias should have been created in derived stage 10605, got error: %q", result)
	}
	if !strings.Contains(result, "AliasID: 9999") {
		t.Errorf("expected AliasID in success message, got %q", result)
	}
	if !strings.Contains(result, "stage 10605") {
		t.Errorf("expected derived stage 10605 in success message, got %q", result)
	}
}

// ---- show-task -------------------------------------------------------------

func TestShowTaskSchemaRequiresNonEmptyIdentifier(t *testing.T) {
	var schema map[string]interface{}
	for _, tool := range allToolDefs() {
		if tool.Name == "show-task" {
			schema, _ = tool.InputSchema.(map[string]interface{})
			break
		}
	}
	if schema == nil {
		t.Fatal("show-task schema not found")
	}
	anyOf, ok := schema["anyOf"].([]map[string]interface{})
	if !ok || len(anyOf) != 2 {
		t.Fatalf("show-task schema must require task_id or ref, got %#v", schema["anyOf"])
	}
	properties := schema["properties"].(map[string]interface{})
	for _, key := range []string{"task_id", "ref"} {
		property := properties[key].(map[string]interface{})
		if property["minLength"] != 1 {
			t.Errorf("%s minLength = %#v, want 1", key, property["minLength"])
		}
	}
}

// mockShowTaskServer answers a single show-task op, recording the op it was
// asked for so the caller can assert on the wire shape.
func mockShowTaskServer(t *testing.T, reply map[string]interface{}) *[]map[string]interface{} {
	t.Helper()
	var seen []map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Ops []map[string]interface{} `json:"ops"`
		}
		json.NewDecoder(r.Body).Decode(&body) //nolint:errcheck
		seen = append(seen, body.Ops...)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{ //nolint:errcheck
			"request_proc": "ok",
			"ops":          []interface{}{reply},
		})
	}))
	t.Cleanup(srv.Close)

	origAccount := accountURL
	accountURL = srv.URL
	t.Cleanup(func() { accountURL = origAccount })

	apiURL = srv.URL
	apiToken = "test-token"
	workspaceID = "1"
	stageID = 10605
	return &seen
}

func TestHandleToolCall_ShowTask_MissingProcessID(t *testing.T) {
	resetGlobals(t)
	mockShowTaskServer(t, map[string]interface{}{"proc": "ok"})
	result, isErr := handleToolCall(context.Background(), "show-task", map[string]interface{}{
		"ref": "abc",
	})
	if !isErr {
		t.Error("expected isError=true when process_id missing")
	}
	_ = result
}

func TestHandleToolCall_ShowTask_MissingRefAndTaskID(t *testing.T) {
	resetGlobals(t)
	mockShowTaskServer(t, map[string]interface{}{"proc": "ok"})
	result, isErr := handleToolCall(context.Background(), "show-task", map[string]interface{}{
		"process_id": float64(123),
	})
	if !isErr {
		t.Error("expected isError=true when both ref and task_id missing")
	}
	if !strings.Contains(result, "task_id or ref") {
		t.Errorf("expected the message to name both identifiers, got %q", result)
	}
}

// The whole point of the tool: a bare ref must resolve without the caller
// knowing which node the task sits in, and the answer must carry data/obj_id/
// node_id rather than just an "ok".
func TestHandleToolCall_ShowTask_ByRefReturnsFullTask(t *testing.T) {
	resetGlobals(t)
	seen := mockShowTaskServer(t, map[string]interface{}{
		"proc":    "ok",
		"obj_id":  "task-555",
		"node_id": "a1b2c3d4e5f60718293a4b5c",
		"status":  "processing",
		"data":    map[string]interface{}{"amount": float64(100)},
	})

	result, isErr := handleToolCall(context.Background(), "show-task", map[string]interface{}{
		"process_id": float64(123),
		"ref":        "REF_98765",
	})
	if isErr {
		t.Fatalf("expected success, got error: %q", result)
	}
	for _, want := range []string{"task-555", "a1b2c3d4e5f60718293a4b5c", "processing", "amount"} {
		if !strings.Contains(result, want) {
			t.Errorf("result is missing %q: %s", want, result)
		}
	}

	if len(*seen) != 1 {
		t.Fatalf("expected exactly 1 op (a lookup, not a scan), got %d", len(*seen))
	}
	op := (*seen)[0]
	if op["type"] != "show" || op["obj"] != "task" {
		t.Errorf("unexpected op kind: %v", op)
	}
	if op["ref"] != "REF_98765" {
		t.Errorf("ref not sent on the wire: %v", op)
	}
	if _, ok := op["obj_id"]; ok {
		t.Errorf("obj_id must be absent when only ref was supplied: %v", op)
	}
}

// task_id wins when both identifiers are supplied, and only one lands on the
// wire — sending both would let the API key the lookup ambiguously.
func TestHandleToolCall_ShowTask_TaskIDWinsOverRef(t *testing.T) {
	resetGlobals(t)
	seen := mockShowTaskServer(t, map[string]interface{}{
		"proc":   "ok",
		"obj_id": "task-555",
	})

	_, isErr := handleToolCall(context.Background(), "show-task", map[string]interface{}{
		"process_id": float64(123),
		"task_id":    "task-555",
		"ref":        "REF_98765",
	})
	if isErr {
		t.Fatal("expected success")
	}
	op := (*seen)[0]
	if op["obj_id"] != "task-555" {
		t.Errorf("expected obj_id on the wire, got %v", op)
	}
	if _, ok := op["ref"]; ok {
		t.Errorf("ref must not be sent alongside obj_id: %v", op)
	}
}

// A ref that matches nothing comes back as an op with proc != "ok"; the API's
// own description must reach the caller instead of a generic failure.
func TestHandleToolCall_ShowTask_NotFoundSurfacesAPIDescription(t *testing.T) {
	resetGlobals(t)
	mockShowTaskServer(t, map[string]interface{}{
		"proc":        "error",
		"description": "Object not found",
	})

	result, isErr := handleToolCall(context.Background(), "show-task", map[string]interface{}{
		"process_id": float64(123),
		"ref":        "nope",
	})
	if !isErr {
		t.Fatalf("expected isError=true for an unresolvable ref, got %q", result)
	}
	if !strings.Contains(result, "Object not found") {
		t.Errorf("expected the API description in the error, got %q", result)
	}
}

// showTask must never claim success on a non-ok op that carries no
// description — that would hand callers a zero-valued snapshot.
func TestShowTask_NonOkWithoutDescriptionStillErrors(t *testing.T) {
	resetGlobals(t)
	mockShowTaskServer(t, map[string]interface{}{"proc": "error"})

	snap, err := showTask(NewValidator(context.Background(), 123), 123, "", "ref")
	if err == nil {
		t.Fatalf("expected an error, got snapshot %+v", snap)
	}
}

// ---- modify-task / delete-task argument validation -------------------------

func TestHandleToolCall_ModifyTask_MissingProcessID(t *testing.T) {
	resetGlobals(t)
	result, isErr := handleToolCall(context.Background(), "modify-task", map[string]interface{}{
		"data": `{}`,
	})
	if !isErr {
		t.Error("expected isError=true when process_id missing")
	}
	_ = result
}

func TestHandleToolCall_ModifyTask_MissingRefAndTaskID(t *testing.T) {
	resetGlobals(t)
	result, isErr := handleToolCall(context.Background(), "modify-task", map[string]interface{}{
		"process_id": float64(123),
		"data":       `{}`,
	})
	if !isErr {
		t.Error("expected isError=true when both ref and task_id missing")
	}
	_ = result
}

func TestHandleToolCall_ModifyTask_BadDataJSON(t *testing.T) {
	resetGlobals(t)
	result, isErr := handleToolCall(context.Background(), "modify-task", map[string]interface{}{
		"process_id": float64(123),
		"task_id":    "abc",
		"data":       `not-json`,
	})
	if !isErr {
		t.Error("expected isError=true for bad data JSON")
	}
	_ = result
}

// Task data is structured, so models pass it through the cz-tasks router as an
// object; that used to fail with "must be a string" and cost a retry with the
// same data serialized. Both forms must reach the API as the same object.
func TestHandleToolCall_ModifyTask_DataObjectOrString(t *testing.T) {
	for name, data := range map[string]interface{}{
		"object": map[string]interface{}{"status": "paid", "amount": float64(21)},
		"string": `{"status":"paid","amount":21}`,
	} {
		t.Run(name, func(t *testing.T) {
			resetGlobals(t)
			seen := mockShowTaskServer(t, map[string]interface{}{"proc": "ok", "obj_id": "task-555"})

			result, isErr := handleToolCall(context.Background(), "cz-tasks", map[string]interface{}{
				"action": "modify-task",
				"args":   map[string]interface{}{"process_id": float64(123), "ref": "REF_1", "data": data},
			})
			if isErr {
				t.Fatalf("expected success, got error: %q", result)
			}
			if len(*seen) != 1 {
				t.Fatalf("expected a single modify op, got %v", *seen)
			}
			got, _ := (*seen)[0]["data"].(map[string]interface{})
			if got["status"] != "paid" || got["amount"] != float64(21) || len(got) != 2 {
				t.Errorf("modify op data = %v, want {status:paid amount:21}", (*seen)[0]["data"])
			}
		})
	}
}

func TestHandleToolCall_ModifyTask_DataWrongType(t *testing.T) {
	resetGlobals(t)
	seen := mockShowTaskServer(t, map[string]interface{}{"proc": "ok"})
	result, isErr := handleToolCall(context.Background(), "modify-task", map[string]interface{}{
		"process_id": float64(123),
		"task_id":    "abc",
		"data":       []interface{}{"a"},
	})
	if !isErr || !strings.Contains(result, "data") {
		t.Errorf("expected an error naming data for an array, got %q", result)
	}
	if len(*seen) != 0 {
		t.Errorf("no request may be sent for unreadable data, got %v", *seen)
	}
}

// ---- deepMerge unit tests ---------------------------------------------------

func TestDeepMerge_ShallowScalar(t *testing.T) {
	dst := map[string]interface{}{"a": 1, "b": 2}
	src := map[string]interface{}{"b": 99, "c": 3}
	got := deepMerge(dst, src)
	if got["a"] != 1 || got["b"] != 99 || got["c"] != 3 {
		t.Errorf("unexpected result: %v", got)
	}
}

func TestDeepMerge_NestedObjectPreservesExistingKeys(t *testing.T) {
	dst := map[string]interface{}{
		"currencies": map[string]interface{}{
			"count": 5, "ms": 100, "seconds": 1, "value": 42, "Requests ": 10,
		},
	}
	src := map[string]interface{}{
		"currencies": map[string]interface{}{
			"usd": 1, "eur": 2, "gbp": 3, "jpy": 4,
		},
	}
	got := deepMerge(dst, src)
	cur, ok := got["currencies"].(map[string]interface{})
	if !ok {
		t.Fatalf("currencies not a map: %T", got["currencies"])
	}
	// original keys must survive
	for _, k := range []string{"count", "ms", "seconds", "value", "Requests "} {
		if _, exists := cur[k]; !exists {
			t.Errorf("key %q was lost after deep merge", k)
		}
	}
	// new keys must be present
	for _, k := range []string{"usd", "eur", "gbp", "jpy"} {
		if _, exists := cur[k]; !exists {
			t.Errorf("new key %q missing after deep merge", k)
		}
	}
}

func TestDeepMerge_NestedObjectScalarOverwrites(t *testing.T) {
	// When src has a scalar at a key that dst has a map, src wins.
	dst := map[string]interface{}{"x": map[string]interface{}{"a": 1}}
	src := map[string]interface{}{"x": "flat"}
	got := deepMerge(dst, src)
	if got["x"] != "flat" {
		t.Errorf("expected scalar overwrite, got %v", got["x"])
	}
}

func TestDeepMerge_DoesNotMutateDst(t *testing.T) {
	dst := map[string]interface{}{"a": map[string]interface{}{"k": 1}}
	src := map[string]interface{}{"a": map[string]interface{}{"k": 2}}
	_ = deepMerge(dst, src)
	inner := dst["a"].(map[string]interface{})
	if inner["k"] != 1 {
		t.Error("deepMerge mutated dst")
	}
}

func TestHandleToolCall_DeleteTask_MissingRefAndTaskID(t *testing.T) {
	resetGlobals(t)
	result, isErr := handleToolCall(context.Background(), "delete-task", map[string]interface{}{
		"process_id": float64(123),
	})
	if !isErr {
		t.Error("expected isError=true when both ref and task_id missing")
	}
	_ = result
}

// Models copied node_id (and obj_id) from a listing into delete-task and spent a
// call on the unknown-argument error. node_id is ignored in favour of the
// task's current node; obj_id is the task id under its API name.
func TestHandleToolCall_DeleteTask_RedundantNodeAndObjID(t *testing.T) {
	resetGlobals(t)
	seen := mockShowTaskServer(t, map[string]interface{}{"proc": "ok", "obj_id": "task-1", "node_id": "current-node"})

	result, isErr := handleToolCall(context.Background(), "cz-tasks", map[string]interface{}{
		"action": "delete-task",
		"args": map[string]interface{}{
			"process_id": float64(123),
			"obj_id":     "task-1",
			"node_id":    "stale-node",
		},
	})
	if isErr {
		t.Fatalf("expected success, got error: %q", result)
	}
	if len(*seen) != 2 {
		t.Fatalf("expected show + delete ops, got %v", *seen)
	}
	if (*seen)[0]["obj_id"] != "task-1" {
		t.Errorf("show op obj_id = %v, want task-1", (*seen)[0]["obj_id"])
	}
	del := (*seen)[1]
	if del["type"] != "delete" || del["obj_id"] != "task-1" || del["node_id"] != "current-node" {
		t.Errorf("delete op = %v, want obj_id task-1 on the resolved node current-node", del)
	}
}

func TestHandleToolCall_DeleteTask_ConflictingObjIDAndTaskID(t *testing.T) {
	resetGlobals(t)
	seen := mockShowTaskServer(t, map[string]interface{}{"proc": "ok"})
	result, isErr := handleToolCall(context.Background(), "delete-task", map[string]interface{}{
		"process_id": float64(123),
		"task_id":    "task-1",
		"obj_id":     "task-2",
	})
	// The unknown-argument error also names obj_id, so match the conflict
	// message itself: only it shows obj_id is read as task_id.
	if !isErr || !strings.Contains(result, "obj_id and task_id are the same argument") {
		t.Errorf("expected the obj_id/task_id conflict error, got isErr=%v %q", isErr, result)
	}
	if len(*seen) != 0 {
		t.Errorf("no request may be sent for conflicting ids, got %v", *seen)
	}
}

// ---- list-task-history / list-node-tasks argument validation ---------------

func TestHandleToolCall_ListTaskHistory_MissingArg(t *testing.T) {
	resetGlobals(t)
	result, isErr := handleToolCall(context.Background(), "list-task-history", map[string]interface{}{})
	if !isErr {
		t.Error("expected isError=true when process_id missing")
	}
	_ = result
}

func TestHandleToolCall_ListTaskHistory_MissingRefAndTaskID(t *testing.T) {
	resetGlobals(t)
	mockTaskHistoryServer(t)
	result, isErr := handleToolCall(context.Background(), "list-task-history", map[string]interface{}{
		"process_id": float64(123),
	})
	if !isErr || !strings.Contains(result, "task_id or ref") {
		t.Errorf("expected an error naming both identifiers, got isErr=%v %q", isErr, result)
	}
}

// conv_id is the Corezoid API's name for a process id; cz-tasks actions accept
// it as an alias of process_id instead of rejecting it as unknown.
func TestHandleToolCall_ListTaskHistory_ConvIDAliasViaRouter(t *testing.T) {
	resetGlobals(t)
	seen := mockTaskHistoryServer(t)

	result, isErr := handleToolCall(context.Background(), "cz-tasks", map[string]interface{}{
		"action": "list-task-history",
		"args":   map[string]interface{}{"conv_id": float64(123), "task_id": "task-777"},
	})
	if isErr {
		t.Fatalf("conv_id must be accepted as process_id, got error: %q", result)
	}
	if len(*seen) != 1 || fmt.Sprint((*seen)[0]["conv_id"]) != "123" {
		t.Errorf("history op must target conv 123, got %v", *seen)
	}
}

// mockTaskHistoryServer answers show-task ops with a fixed obj_id and
// task_history ops with a one-step history, recording every op it was sent.
func mockTaskHistoryServer(t *testing.T) *[]map[string]interface{} {
	t.Helper()
	var seen []map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Ops []map[string]interface{} `json:"ops"`
		}
		json.NewDecoder(r.Body).Decode(&body) //nolint:errcheck
		seen = append(seen, body.Ops...)
		reply := map[string]interface{}{"proc": "ok", "obj_id": "task-555", "node_id": "a1b2c3d4e5f60718293a4b5c"}
		if len(body.Ops) > 0 && body.Ops[0]["obj"] == "task_history" {
			reply = map[string]interface{}{"proc": "ok", "list": []interface{}{
				map[string]interface{}{"node_id": "a1b2c3d4e5f60718293a4b5c", "node_prev_id": "history-step"},
			}}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{ //nolint:errcheck
			"request_proc": "ok",
			"ops":          []interface{}{reply},
		})
	}))
	t.Cleanup(srv.Close)

	origAccount := accountURL
	accountURL = srv.URL
	t.Cleanup(func() { accountURL = origAccount })

	apiURL = srv.URL
	apiToken = "test-token"
	workspaceID = "1"
	stageID = 10605
	return &seen
}

// The history action must accept the same ref show-task does: called through
// the cz-tasks router with a ref, it resolves the task_id via show and then
// asks for the history of that task_id.
func TestHandleToolCall_ListTaskHistory_ByRefViaRouter(t *testing.T) {
	resetGlobals(t)
	seen := mockTaskHistoryServer(t)

	result, isErr := handleToolCall(context.Background(), "cz-tasks", map[string]interface{}{
		"action": "list-task-history",
		"args":   map[string]interface{}{"process_id": float64(123), "ref": "REF_98765"},
	})
	if isErr {
		t.Fatalf("expected success, got error: %q", result)
	}
	if !strings.Contains(result, "history-step") {
		t.Errorf("expected the history in the result, got %s", result)
	}
	if len(*seen) != 2 {
		t.Fatalf("expected a show op then a history op, got %d ops: %v", len(*seen), *seen)
	}
	show, hist := (*seen)[0], (*seen)[1]
	if show["obj"] != "task" || show["ref"] != "REF_98765" {
		t.Errorf("first op must resolve the ref via show-task, got %v", show)
	}
	if hist["obj"] != "task_history" || hist["obj_id"] != "task-555" {
		t.Errorf("history op must use the resolved task_id, got %v", hist)
	}
}

// With task_id given, no resolve round-trip is made.
func TestHandleToolCall_ListTaskHistory_ByTaskIDSkipsLookup(t *testing.T) {
	resetGlobals(t)
	seen := mockTaskHistoryServer(t)

	result, isErr := handleToolCall(context.Background(), "list-task-history", map[string]interface{}{
		"process_id": float64(123), "task_id": "task-777", "ref": "REF_98765",
	})
	if isErr {
		t.Fatalf("expected success, got error: %q", result)
	}
	if len(*seen) != 1 || (*seen)[0]["obj"] != "task_history" || (*seen)[0]["obj_id"] != "task-777" {
		t.Errorf("expected a single history op for task-777, got %v", *seen)
	}
}

func TestHandleToolCall_ListNodeTasks_MissingArg(t *testing.T) {
	resetGlobals(t)
	result, isErr := handleToolCall(context.Background(), "list-node-tasks", map[string]interface{}{})
	if !isErr {
		t.Error("expected isError=true when process_id missing")
	}
	_ = result
}

// nodeTasksServer answers list_node_tasks with n tasks, each carrying a ~6 KB
// data payload — the shape that made a limit-10 page cost ~60 KB.
func nodeTasksServer(t *testing.T, n int) {
	t.Helper()
	big := strings.Repeat("x", 6000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		list := make([]interface{}, n)
		for i := range list {
			list[i] = map[string]interface{}{
				"obj_id":      fmt.Sprintf("task-%d", i),
				"ref":         fmt.Sprintf("ref-%d", i),
				"status":      "processed",
				"create_time": 1700000000 + i,
				"data": map[string]interface{}{
					"order_id": fmt.Sprintf("A-%d", i),
					"amount":   float64(i * 10),
					// An untyped set_param stores numbers as strings.
					"chat_id":  fmt.Sprintf("%d", 1000+i),
					"customer": map[string]interface{}{"id": float64(i)},
					"blob":     big,
				},
			}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{ //nolint:errcheck
			"request_proc": "ok",
			"ops":          []interface{}{map[string]interface{}{"proc": "ok", "list": list}},
		})
	}))
	t.Cleanup(srv.Close)
	origAccount := accountURL
	accountURL = srv.URL
	t.Cleanup(func() { accountURL = origAccount })
	apiURL = srv.URL
	apiToken = "test-token"
	workspaceID = "1"
	stageID = 1
}

func listNodeTasksOp(t *testing.T, args map[string]interface{}) (map[string]interface{}, string) {
	t.Helper()
	args["process_id"] = float64(123)
	args["node_id"] = "aaaaaaaaaaaaaaaaaaaaaaaa"
	result, isErr := handleToolCall(context.Background(), "list-node-tasks", args)
	if isErr {
		t.Fatalf("list-node-tasks failed: %s", result)
	}
	var resp map[string]interface{}
	if err := json.Unmarshal([]byte(result), &resp); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, result)
	}
	return resp["ops"].([]interface{})[0].(map[string]interface{}), result
}

func TestHandleToolCall_ListNodeTasks_CompactByDefault(t *testing.T) {
	resetGlobals(t)
	nodeTasksServer(t, 10)

	op, result := listNodeTasksOp(t, map[string]interface{}{"limit": float64(10)})
	if len(result) > 5000 {
		t.Errorf("default output is %d bytes for 10 tasks; want compact (< 5000)", len(result))
	}
	list := op["list"].([]interface{})
	if len(list) != 10 {
		t.Fatalf("got %d tasks, want 10", len(list))
	}
	task := list[0].(map[string]interface{})
	if _, ok := task["data"]; ok {
		t.Error("compact task must not carry data")
	}
	for _, k := range []string{"obj_id", "ref", "status", "create_time", "data_bytes"} {
		if _, ok := task[k]; !ok {
			t.Errorf("compact task missing %q", k)
		}
	}
	// The key names are what fields and filter need; without them the caller
	// has to fetch mode=full just to learn them.
	keys, _ := json.Marshal(op["data_keys"])
	if string(keys) != `["amount","blob","chat_id","customer","order_id"]` {
		t.Errorf("op data_keys = %s, want the sorted top-level data keys", keys)
	}
}

func TestHandleToolCall_ListNodeTasks_FieldsAndFilter(t *testing.T) {
	resetGlobals(t)
	nodeTasksServer(t, 10)

	op, _ := listNodeTasksOp(t, map[string]interface{}{
		"fields": []interface{}{"order_id", "customer.id"},
		"filter": map[string]interface{}{"amount": float64(30)},
	})
	list := op["list"].([]interface{})
	if len(list) != 1 || op["scanned"] != float64(10) || op["returned"] != float64(1) {
		t.Fatalf("filter: got %d tasks (scanned=%v returned=%v), want 1 of 10", len(list), op["scanned"], op["returned"])
	}
	task := list[0].(map[string]interface{})
	fields := task["fields"].(map[string]interface{})
	if fields["order_id"] != "A-3" || fields["customer.id"] != float64(3) || len(fields) != 2 {
		t.Errorf("fields: got %v, want only order_id=A-3 and customer.id=3", fields)
	}
	// {"customer.id": 3} is not the task's data shape; under data it reads as
	// a payload modify-task would write back as a literal "customer.id" key.
	if _, ok := task["data"]; ok {
		t.Errorf("fields output must not be under data, got data %v", task["data"])
	}
	if _, ok := op["data_keys"]; ok {
		t.Error("data_keys belongs to compact output only")
	}
}

// A filter must not miss a task because the caller typed the value as a
// number and the task holds it as a string, or the other way round: the
// caller would read returned=0 as "the task is not in this node".
func TestHandleToolCall_ListNodeTasks_FilterIgnoresScalarType(t *testing.T) {
	resetGlobals(t)
	nodeTasksServer(t, 10)

	for _, filter := range []map[string]interface{}{
		{"chat_id": float64(1003)},
		{"amount": "30"},
		{"chat_id": "1003", "customer.id": float64(3)},
	} {
		op, _ := listNodeTasksOp(t, map[string]interface{}{"filter": filter})
		list := op["list"].([]interface{})
		if len(list) != 1 || list[0].(map[string]interface{})["ref"] != "ref-3" {
			t.Errorf("filter %v: got %d tasks, want only ref-3", filter, len(list))
		}
	}

	op, _ := listNodeTasksOp(t, map[string]interface{}{"filter": map[string]interface{}{"chat_id": float64(1003.5)}})
	if n := len(op["list"].([]interface{})); n != 0 {
		t.Errorf("filter chat_id=1003.5 matched %d tasks, want 0", n)
	}
}

// mode=full and fields return values a caller edits and sends back through
// modify-task, so they must be the task's real data unless truncation was
// asked for: a value cut by default would be written back shortened.
func TestHandleToolCall_ListNodeTasks_TruncationIsOptIn(t *testing.T) {
	resetGlobals(t)
	nodeTasksServer(t, 1)

	for key, args := range map[string]map[string]interface{}{
		"data":   {"mode": "full"},
		"fields": {"fields": []interface{}{"blob"}},
	} {
		op, _ := listNodeTasksOp(t, args)
		data := op["list"].([]interface{})[0].(map[string]interface{})[key].(map[string]interface{})
		if n := len(data["blob"].(string)); n != 6000 {
			t.Errorf("%v: blob is %d bytes, want the whole 6000 without max_value_length", args, n)
		}
	}

	op, _ := listNodeTasksOp(t, map[string]interface{}{"mode": "full", "max_value_length": float64(200)})
	data := op["list"].([]interface{})[0].(map[string]interface{})["data"].(map[string]interface{})
	blob := data["blob"].(string)
	if len(blob) > 300 || !strings.Contains(blob, "truncated, 6000 chars total") {
		t.Errorf("max_value_length=200 should truncate and mark the value, got %d bytes", len(blob))
	}
}

func TestHandleToolCall_ListNodeTasks_BadMode(t *testing.T) {
	resetGlobals(t)
	nodeTasksServer(t, 1)
	result, isErr := handleToolCall(context.Background(), "list-node-tasks", map[string]interface{}{
		"process_id": float64(123), "node_id": "aaaaaaaaaaaaaaaaaaaaaaaa", "mode": "everything",
	})
	if !isErr || !strings.Contains(result, "mode") {
		t.Errorf("expected mode validation error, got %q", result)
	}
}

// ---- add-chart / modify-chart / get-chart ----------------------------------

func TestHandleToolCall_AddChart_MissingArg(t *testing.T) {
	resetGlobals(t)
	result, isErr := handleToolCall(context.Background(), "add-chart", map[string]interface{}{})
	if !isErr {
		t.Error("expected isError=true when args missing")
	}
	_ = result
}

func TestHandleToolCall_AddChart_BadSeriesJSON(t *testing.T) {
	resetGlobals(t)
	result, isErr := handleToolCall(context.Background(), "add-chart", map[string]interface{}{
		"dashboard_id": float64(1),
		"name":         "chart",
		"chart_type":   "line",
		"series":       "not-json",
	})
	if !isErr {
		t.Error("expected isError=true for bad series JSON")
	}
	_ = result
}

func TestHandleToolCall_ModifyChart_MissingArg(t *testing.T) {
	resetGlobals(t)
	result, isErr := handleToolCall(context.Background(), "modify-chart", map[string]interface{}{})
	if !isErr {
		t.Error("expected isError=true when args missing")
	}
	_ = result
}

func TestHandleToolCall_GetChart_MissingArg(t *testing.T) {
	resetGlobals(t)
	result, isErr := handleToolCall(context.Background(), "get-chart", map[string]interface{}{})
	if !isErr {
		t.Error("expected isError=true when args missing")
	}
	_ = result
}

// ---- set-dashboard-layout --------------------------------------------------

func TestHandleToolCall_SetDashboardLayout_MissingArg(t *testing.T) {
	resetGlobals(t)
	result, isErr := handleToolCall(context.Background(), "set-dashboard-layout", map[string]interface{}{})
	if !isErr {
		t.Error("expected isError=true when args missing")
	}
	_ = result
}

func TestHandleToolCall_SetDashboardLayout_BadGrid(t *testing.T) {
	resetGlobals(t)
	result, isErr := handleToolCall(context.Background(), "set-dashboard-layout", map[string]interface{}{
		"dashboard_id": float64(1),
		"grid":         "not-json",
	})
	if !isErr {
		t.Error("expected isError=true for bad grid JSON")
	}
	_ = result
}

func TestHandleToolCall_SetDashboardLayout_MissingChartID(t *testing.T) {
	resetGlobals(t)
	result, isErr := handleToolCall(context.Background(), "set-dashboard-layout", map[string]interface{}{
		"dashboard_id": float64(1),
		"grid":         `[{"x":0,"y":0,"width":1,"height":1}]`,
	})
	if !isErr {
		t.Error("expected isError=true for grid entry without chart_id")
	}
	_ = result
}

// ---- list-projects / list-stages argument validation -----------------------

func TestHandleToolCall_ListProjects_MissingArg(t *testing.T) {
	resetGlobals(t)
	// Missing company_id.
	result, isErr := handleToolCall(context.Background(), "list-projects", map[string]interface{}{})
	if !isErr {
		t.Error("expected isError=true when company_id missing")
	}
	_ = result
}

func TestHandleToolCall_ListStages_MissingArg(t *testing.T) {
	resetGlobals(t)
	result, isErr := handleToolCall(context.Background(), "list-stages", map[string]interface{}{})
	if !isErr {
		t.Error("expected isError=true when project_id missing")
	}
	_ = result
}

// ---- show-process -----------------------------------------------------------

func TestHandleToolCall_ShowProcess_OK(t *testing.T) {
	resetGlobals(t)
	srv, _ := mockAPIServer(t, func(ops []map[string]interface{}) interface{} {
		return lifecycleResponse(map[string]interface{}{
			"proc": "ok", "obj_id": float64(1922026), "title": "Receiver: API GW /create_smart_api",
			"description": "", "status": "active", "conv_type": "process",
			"parent_obj_id": float64(600), "parent_obj_type": "folder",
			"project_id": float64(623461), "stage_id": float64(623462), "immutable": true,
			"owner_id": float64(78545), "owner_login": "andrii.chaban@corezoid.com",
		})
	})
	setProjectAuth(t, srv.URL)
	setVarTestAuth(t)

	result, isErr := handleToolCall(context.Background(), "show-process", map[string]interface{}{
		"process_id": float64(1922026),
	})
	if isErr {
		t.Fatalf("unexpected error: %s", result)
	}
	for _, want := range []string{"1922026", "andrii.chaban@corezoid.com", "owner_id=78545", "project_id=623461", "stage_id=623462"} {
		if !strings.Contains(result, want) {
			t.Errorf("output missing %q: %s", want, result)
		}
	}
}

func TestHandleToolCall_ShowProcess_MissingArg(t *testing.T) {
	resetGlobals(t)
	result, isErr := handleToolCall(context.Background(), "show-process", map[string]interface{}{})
	if !isErr {
		t.Error("expected isError=true when process_id missing")
	}
	_ = result
}

func TestHandleToolCall_ListAliases_MissingArg(t *testing.T) {
	resetGlobals(t)
	result, isErr := handleToolCall(context.Background(), "list-aliases", map[string]interface{}{
		"project_id": float64(1),
		"stage_id":   float64(1),
	})
	if !isErr {
		t.Error("expected isError=true when company_id missing")
	}
	_ = result
}

// ---- run-task argument validation ------------------------------------------

func TestHandleToolCall_RunTask_BadFilename(t *testing.T) {
	resetGlobals(t)
	dir := t.TempDir()
	p := filepath.Join(dir, "noid.conv.json")
	os.WriteFile(p, []byte(`{}`), 0644) //nolint:errcheck

	result, isErr := handleToolCall(context.Background(), "run-task", map[string]interface{}{
		"process_path": p,
		"data":         `{}`,
	})
	if !isErr {
		t.Error("expected isError=true for bad filename")
	}
	_ = result
}

func TestHandleToolCall_RunTask_MissingData(t *testing.T) {
	resetGlobals(t)
	dir := t.TempDir()
	p := filepath.Join(dir, "123_proc.conv.json")
	os.WriteFile(p, []byte(`{}`), 0644) //nolint:errcheck

	result, isErr := handleToolCall(context.Background(), "run-task", map[string]interface{}{
		"process_path": p,
	})
	if !isErr {
		t.Error("expected isError=true when data missing")
	}
	_ = result
}

func TestHandleRunTask_UsesDeployedProcessWithoutRedeploy(t *testing.T) {
	resetGlobals(t)
	var operations []string
	srv, _ := mockAPIServer(t, func(ops []map[string]interface{}) interface{} {
		if len(ops) != 1 {
			return map[string]interface{}{"request_proc": "error", "description": "unexpected operation count"}
		}
		obj, _ := ops[0]["obj"].(string)
		typ, _ := ops[0]["type"].(string)
		operations = append(operations, obj+":"+typ)
		switch obj + ":" + typ {
		case "conv:list":
			return map[string]interface{}{
				"request_proc": "ok",
				"ops": []interface{}{map[string]interface{}{
					"proc": "ok",
					"list": []interface{}{map[string]interface{}{
						"scheme": map[string]interface{}{"nodes": []interface{}{
							map[string]interface{}{
								"id": "server-final", "title": "Final", "obj_type": float64(2),
								"extra": `{"icon":""}`,
							},
						}},
					}},
				}},
			}
		case "task:create":
			return map[string]interface{}{
				"request_proc": "ok",
				"ops":          []interface{}{map[string]interface{}{"proc": "ok"}},
			}
		case "task:show":
			return map[string]interface{}{
				"request_proc": "ok",
				"ops": []interface{}{map[string]interface{}{
					"proc": "ok", "obj_id": "task-1", "node_id": "server-final",
					"data": map[string]interface{}{"result": "ok"},
				}},
			}
		default:
			return map[string]interface{}{"request_proc": "error", "description": "unexpected mutating operation"}
		}
	})
	setProjectAuth(t, srv.URL)

	dir := t.TempDir()
	t.Chdir(dir)
	path := filepath.Join(dir, "123_runtime.conv.json")
	localDraft := []byte(`this intentionally is not a deployable process`)
	if err := os.WriteFile(path, localDraft, 0644); err != nil {
		t.Fatal(err)
	}
	originalFirstPoll := runTaskFirstPollAfter
	originalPollEvery := runTaskPollEvery
	runTaskFirstPollAfter = time.Millisecond
	runTaskPollEvery = time.Millisecond
	t.Cleanup(func() {
		runTaskFirstPollAfter = originalFirstPoll
		runTaskPollEvery = originalPollEvery
	})

	result, isErr := handleRunTask(context.Background(), map[string]interface{}{
		"process_path": filepath.Base(path), "data": `{}`, "ref": "read-only-run", "wait_sec": 1,
	})
	if isErr || !strings.Contains(result, "Task completed") || !strings.Contains(result, "NodeName: Final") {
		t.Fatalf("read-only task run failed: %s", result)
	}
	if got := strings.Join(operations, ","); got != "conv:list,task:create,task:show" {
		t.Fatalf("run-task issued unexpected operations: %s", got)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(localDraft) {
		t.Fatalf("run-task modified the local process file: %q", after)
	}
}

// run-task must work with process_id alone, with no local .conv.json
// anywhere — this is the path a host with no local process repository (e.g.
// the Simulator.Company AI console) uses instead of pull-process + process_path.
func TestHandleRunTask_ProcessIDWithoutLocalFile(t *testing.T) {
	resetGlobals(t)
	var operations []string
	srv, _ := mockAPIServer(t, func(ops []map[string]interface{}) interface{} {
		if len(ops) != 1 {
			return map[string]interface{}{"request_proc": "error", "description": "unexpected operation count"}
		}
		obj, _ := ops[0]["obj"].(string)
		typ, _ := ops[0]["type"].(string)
		operations = append(operations, obj+":"+typ)
		switch obj + ":" + typ {
		case "conv:list":
			return map[string]interface{}{
				"request_proc": "ok",
				"ops": []interface{}{map[string]interface{}{
					"proc": "ok",
					"list": []interface{}{map[string]interface{}{
						"scheme": map[string]interface{}{"nodes": []interface{}{
							map[string]interface{}{
								"id": "server-final", "title": "Final", "obj_type": float64(2),
								"extra": `{"icon":""}`,
							},
						}},
					}},
				}},
			}
		case "task:create":
			return map[string]interface{}{
				"request_proc": "ok",
				"ops":          []interface{}{map[string]interface{}{"proc": "ok"}},
			}
		case "task:show":
			return map[string]interface{}{
				"request_proc": "ok",
				"ops": []interface{}{map[string]interface{}{
					"proc": "ok", "obj_id": "task-1", "node_id": "server-final",
					"data": map[string]interface{}{"result": "ok"},
				}},
			}
		default:
			return map[string]interface{}{"request_proc": "error", "description": "unexpected mutating operation"}
		}
	})
	setProjectAuth(t, srv.URL)

	dir := t.TempDir()
	t.Chdir(dir) // no .conv.json file anywhere — process_id must not need one

	originalFirstPoll := runTaskFirstPollAfter
	originalPollEvery := runTaskPollEvery
	runTaskFirstPollAfter = time.Millisecond
	runTaskPollEvery = time.Millisecond
	t.Cleanup(func() {
		runTaskFirstPollAfter = originalFirstPoll
		runTaskPollEvery = originalPollEvery
	})

	result, isErr := handleRunTask(context.Background(), map[string]interface{}{
		"process_id": float64(123), "data": `{}`, "ref": "process-id-run", "wait_sec": 1,
	})
	if isErr || !strings.Contains(result, "Task completed") || !strings.Contains(result, "NodeName: Final") {
		t.Fatalf("process_id-based task run failed: %s", result)
	}
	if got := strings.Join(operations, ","); got != "conv:list,task:create,task:show" {
		t.Fatalf("run-task issued unexpected operations: %s", got)
	}
}

// runTaskTypedServer rejects a task whose "amount" is not a number, the way
// the platform rejects a value that does not match its declared parameter
// type, records the data of every create it receives, and exports deployed as
// the process scheme.
func runTaskTypedServer(t *testing.T, sent *[]map[string]interface{}, deployed string) string {
	t.Helper()
	dl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("[" + deployed + "]")) //nolint:errcheck
	}))
	t.Cleanup(dl.Close)
	srv, _ := mockAPIServer(t, func(ops []map[string]interface{}) interface{} {
		obj, _ := ops[0]["obj"].(string)
		typ, _ := ops[0]["type"].(string)
		switch {
		case obj == "obj_scheme":
			return map[string]interface{}{"request_proc": "ok", "ops": []interface{}{map[string]interface{}{
				"proc": "ok", "download_url": dl.URL + "/dl",
			}}}
		case obj == "task" && typ == "create":
			data, _ := ops[0]["data"].(map[string]interface{})
			*sent = append(*sent, data)
			if _, ok := data["amount"].(float64); !ok {
				return map[string]interface{}{"request_proc": "ok", "ops": []interface{}{map[string]interface{}{
					"proc": "error", "description": "Value is not valid: amount",
				}}}
			}
			return map[string]interface{}{"request_proc": "ok", "ops": []interface{}{map[string]interface{}{"proc": "ok"}}}
		default:
			return map[string]interface{}{"request_proc": "error", "description": "unexpected operation"}
		}
	})
	return srv.URL
}

const runTaskTypedConv = `{"obj_id":123,"title":"typed","params":[
	{"name":"amount","type":"number","flags":["required","input"]},
	{"name":"active","type":"boolean","flags":["input"]},
	{"name":"tags","type":"array","flags":["input"]},
	{"name":"name","type":"string","flags":["input"]},
	{"name":"result","type":"string","flags":["output"]}
],"scheme":{"nodes":[{"id":"n1"}]}}`

// A string where the process declares a number (#258) used to cost a
// rejected task and a retry: with a local file declaring the types, run-task
// converts the obvious cases and says so.
func TestHandleRunTask_CoercesToDeclaredParamTypes(t *testing.T) {
	resetGlobals(t)
	var sent []map[string]interface{}
	setProjectAuth(t, runTaskTypedServer(t, &sent, runTaskTypedConv))
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile("123_typed.conv.json", []byte(runTaskTypedConv), 0644); err != nil {
		t.Fatal(err)
	}

	result, isErr := handleRunTask(context.Background(), map[string]interface{}{
		"process_path": "123_typed.conv.json",
		"data":         `{"amount":"21","active":"true","tags":"[\"a\"]","name":7,"extra":"5"}`,
		"wait_sec":     0,
	})
	if isErr {
		t.Fatalf("task with coercible values rejected: %s", result)
	}
	if !strings.Contains(result, "Converted task data") || !strings.Contains(result, "amount: string → number") {
		t.Errorf("conversion not reported: %s", result)
	}
	if len(sent) != 1 {
		t.Fatalf("want one create, got %d", len(sent))
	}
	got := sent[0]
	if got["amount"] != float64(21) || got["active"] != true || got["name"] != "7" || got["extra"] != "5" {
		t.Errorf("sent data = %#v", got)
	}
	if tags, _ := got["tags"].([]interface{}); len(tags) != 1 || tags[0] != "a" {
		t.Errorf("tags sent as %#v, want [a]", got["tags"])
	}
}

// A value that cannot be converted safely is sent as given, and the rejection
// names the declared types and the mismatched value instead of only the
// platform's terse error.
func TestHandleRunTask_RejectionListsDeclaredTypes(t *testing.T) {
	resetGlobals(t)
	var sent []map[string]interface{}
	setProjectAuth(t, runTaskTypedServer(t, &sent, runTaskTypedConv))
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile("123_typed.conv.json", []byte(runTaskTypedConv), 0644); err != nil {
		t.Fatal(err)
	}

	result, isErr := handleRunTask(context.Background(), map[string]interface{}{
		"process_path": "123_typed.conv.json", "data": `{"amount":"21.50"}`, "wait_sec": 0,
	})
	if !isErr {
		t.Fatalf("expected rejection: %s", result)
	}
	for _, want := range []string{"Value is not valid: amount", "amount: number, required — sent string", "tags: array", "send numbers and booleans unquoted"} {
		if !strings.Contains(result, want) {
			t.Errorf("result missing %q: %s", want, result)
		}
	}
	if strings.Contains(result, "result: string") {
		t.Errorf("output-only parameter listed as input: %s", result)
	}
}

func TestCoerceValue(t *testing.T) {
	cases := []struct {
		in   interface{}
		typ  string
		want interface{}
		ok   bool
	}{
		{"5", "number", json.Number("5"), true},
		{" -1.5 ", "number", json.Number("-1.5"), true},
		{"007", "number", nil, false},
		{"1e3", "number", nil, false},
		{"12345678901234567890", "number", nil, false},
		{"NaN", "number", nil, false},
		{"+Inf", "number", nil, false},
		{"abc", "number", nil, false},
		{"true", "boolean", true, true},
		{"yes", "boolean", nil, false},
		{json.Number("42"), "string", "42", true},
		{json.Number("1234567890123456789"), "string", "1234567890123456789", true},
		{float64(42), "string", "42", true},
		{false, "string", "false", true},
		{`{"a":1}`, "array", nil, false},
		{"not json", "object", nil, false},
		{json.Number("1"), "boolean", nil, false},
	}
	for _, tc := range cases {
		got, ok := coerceValue(tc.in, tc.typ)
		if ok != tc.ok || (ok && got != tc.want) {
			t.Errorf("coerceValue(%#v, %s) = %#v, %v; want %#v, %v", tc.in, tc.typ, got, ok, tc.want, tc.ok)
		}
	}
	if got, ok := coerceValue(`{"a":1}`, "object"); !ok || got.(map[string]interface{})["a"] != json.Number("1") {
		t.Errorf("object string not parsed: %#v, %v", got, ok)
	}
}

// Numbers in task data used to go through float64, so an integer beyond 2^53 —
// given directly, or inside a JSON string converted to an array or object —
// reached the platform with other digits.
func TestTaskData_KeepsLargeIntegersExact(t *testing.T) {
	data, err := decodeTaskData(`{"id":9007199254740993,"ext":1234567890123456789,"list":"[9007199254740993]","obj":"{\"id\":9007199254740993}"}`)
	if err != nil {
		t.Fatal(err)
	}
	coerceTaskData(data, map[string]taskParam{
		"ext":  {Name: "ext", Type: "string"},
		"list": {Name: "list", Type: "array"},
		"obj":  {Name: "obj", Type: "object"},
	})
	b, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"ext":"1234567890123456789","id":9007199254740993,"list":[9007199254740993],"obj":{"id":9007199254740993}}`
	if string(b) != want {
		t.Errorf("sent %s\nwant %s", b, want)
	}
	if _, err := decodeTaskData(`{"a":1} {"b":2}`); err == nil {
		t.Error("trailing data after the object must be rejected, as json.Unmarshal did")
	}
}

// The local file may carry parameter changes not yet pushed. Converting to
// its types turned a value the deployed process accepts into one it rejects:
// here the deployed amount is a number, the local draft says string, and a
// correct {"amount":21} must reach the platform unchanged.
func TestHandleRunTask_CoercesToDeployedNotLocalTypes(t *testing.T) {
	resetGlobals(t)
	var sent []map[string]interface{}
	setProjectAuth(t, runTaskTypedServer(t, &sent, runTaskTypedConv))
	t.Chdir(t.TempDir())
	draft := strings.Replace(runTaskTypedConv, `"name":"amount","type":"number"`, `"name":"amount","type":"string"`, 1)
	if err := os.WriteFile("123_typed.conv.json", []byte(draft), 0644); err != nil {
		t.Fatal(err)
	}

	result, isErr := handleRunTask(context.Background(), map[string]interface{}{
		"process_path": "123_typed.conv.json", "data": `{"amount":21}`, "wait_sec": 0,
	})
	if isErr {
		t.Fatalf("value valid for the deployed process rejected: %s", result)
	}
	if strings.Contains(result, "Converted") {
		t.Errorf("nothing should be converted: %s", result)
	}
	if len(sent) != 1 || sent[0]["amount"] != float64(21) {
		t.Errorf("sent data = %#v, want amount 21 as a number", sent)
	}
}

// runTaskParkedServer serves a deployed process with one node of each kind
// run-task tells apart, keeps the task on taskNodeID, and records each
// operation it receives.
func runTaskParkedServer(t *testing.T, operations *[]string, taskNodeID string) string {
	t.Helper()
	srv, _ := mockAPIServer(t, func(ops []map[string]interface{}) interface{} {
		obj, _ := ops[0]["obj"].(string)
		typ, _ := ops[0]["type"].(string)
		*operations = append(*operations, obj+":"+typ)
		switch obj + ":" + typ {
		case "conv:list":
			return map[string]interface{}{
				"request_proc": "ok",
				"ops": []interface{}{map[string]interface{}{
					"proc": "ok",
					"list": []interface{}{map[string]interface{}{
						"scheme": map[string]interface{}{"nodes": []interface{}{
							map[string]interface{}{"id": "server-delay", "title": "Wait", "obj_type": float64(0),
								"condition": map[string]interface{}{"logics": []interface{}{}, "semaphors": []interface{}{
									map[string]interface{}{"type": "time", "value": float64(60), "dimension": "sec", "to_node_id": "server-final"},
								}}},
							map[string]interface{}{"id": "server-state", "title": "Active users", "obj_type": float64(0),
								"condition": map[string]interface{}{"logics": []interface{}{
									map[string]interface{}{"type": "api_callback", "obj_id_path": "data.id"},
									map[string]interface{}{"type": "go", "to_node_id": "server-final"},
								}}},
							map[string]interface{}{"id": "server-call", "title": "Call billing", "obj_type": float64(0),
								"condition": map[string]interface{}{"logics": []interface{}{
									map[string]interface{}{"type": "api_rpc", "conv_id": float64(456), "err_node_id": "server-error"},
									map[string]interface{}{"type": "go", "to_node_id": "server-final"},
								}}},
							map[string]interface{}{"id": "server-final", "title": "Final", "obj_type": float64(2), "extra": `{"icon":""}`},
							map[string]interface{}{"id": "server-error", "title": "Failed", "obj_type": float64(2), "extra": `{"icon":"error"}`},
						}},
					}},
				}},
			}
		case "task:create":
			return map[string]interface{}{"request_proc": "ok", "ops": []interface{}{map[string]interface{}{"proc": "ok"}}}
		case "task:show":
			return map[string]interface{}{
				"request_proc": "ok",
				"ops": []interface{}{map[string]interface{}{
					"proc": "ok", "obj_id": "task-1", "node_id": taskNodeID, "data": map[string]interface{}{},
				}},
			}
		default:
			return map[string]interface{}{"request_proc": "error", "description": "unexpected operation"}
		}
	})
	return srv.URL
}

// run-task must report a task still on a non-final node at the deadline as in
// progress, not as a failed call (#216) — but only a node that holds tasks by
// design may be called the expected outcome. A task stuck on a Call a Process
// step is a real problem the summary has to name, and an error-icon final node
// is still the one outcome reported as an error.
func TestHandleRunTask_ReportsByNodeKind(t *testing.T) {
	originalFirstPoll := runTaskFirstPollAfter
	originalPollEvery := runTaskPollEvery
	runTaskFirstPollAfter = time.Millisecond
	runTaskPollEvery = 50 * time.Millisecond
	t.Cleanup(func() {
		runTaskFirstPollAfter = originalFirstPoll
		runTaskPollEvery = originalPollEvery
	})

	cases := []struct {
		name, node string
		wantErr    bool
		want       []string
		notWant    []string
	}{
		{name: "delay node", node: "server-delay",
			want:    []string{"Status: in progress", "NodeName: Wait", "NodeType: waiting", "not an error", "TaskRef: parked", "TaskID: task-1"},
			notWant: []string{"slow or stuck"}},
		{name: "state node", node: "server-state",
			want:    []string{"Status: in progress", "NodeName: Active users", "NodeType: waiting", "not an error"},
			notWant: []string{"slow or stuck"}},
		{name: "call process step", node: "server-call",
			want:    []string{"Status: in progress", "NodeName: Call billing", "NodeType: logic (not final)", "slow or stuck"},
			notWant: []string{"not an error", "expected outcome"}},
		{name: "success final node", node: "server-final",
			want: []string{"Task completed", "Status: completed", "NodeName: Final"}},
		{name: "error final node", node: "server-error", wantErr: true,
			want: []string{"Task failed: stopped at error node", "Status: failed", "NodeName: Failed"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetGlobals(t)
			var operations []string
			setProjectAuth(t, runTaskParkedServer(t, &operations, tc.node))
			t.Chdir(t.TempDir())

			result, isErr := handleRunTask(context.Background(), map[string]interface{}{
				"process_id": float64(123), "data": `{}`, "ref": "parked", "wait_sec": 1,
			})
			if isErr != tc.wantErr {
				t.Fatalf("isErr = %v, want %v: %s", isErr, tc.wantErr, result)
			}
			for _, want := range tc.want {
				if !strings.Contains(result, want) {
					t.Errorf("result missing %q: %s", want, result)
				}
			}
			for _, bad := range tc.notWant {
				if strings.Contains(result, bad) {
					t.Errorf("result must not contain %q: %s", bad, result)
				}
			}
		})
	}
}

// wait_sec 0 is fire-and-forget: the task is created and run-task returns
// without reading node metadata or polling show_task.
func TestHandleRunTask_WaitSecZeroDoesNotPoll(t *testing.T) {
	resetGlobals(t)
	var operations []string
	setProjectAuth(t, runTaskParkedServer(t, &operations, "server-delay"))
	t.Chdir(t.TempDir())

	result, isErr := handleRunTask(context.Background(), map[string]interface{}{
		"process_id": float64(123), "data": `{}`, "ref": "fire", "wait_sec": 0,
	})
	if isErr || !strings.Contains(result, "Status: created") || !strings.Contains(result, "TaskRef: fire") {
		t.Fatalf("fire-and-forget run failed: %s", result)
	}
	if got := strings.Join(operations, ","); got != "task:create" {
		t.Fatalf("wait_sec 0 must only create the task, got operations: %s", got)
	}
}

// Calling run-task with neither process_path nor process_id — and no local
// .conv.json to auto-discover — must fail with a message naming both
// accepted alternatives, not a generic "file not found".
func TestHandleRunTask_MissingProcessPathAndProcessID(t *testing.T) {
	resetGlobals(t)
	dir := t.TempDir()
	t.Chdir(dir)

	result, isErr := handleRunTask(context.Background(), map[string]interface{}{
		"data": `{}`,
	})
	if !isErr {
		t.Fatalf("expected isError=true when neither process_path nor process_id is given, got: %s", result)
	}
	if !strings.Contains(result, "process_path") || !strings.Contains(result, "process_id") {
		t.Fatalf("expected error to mention both process_path and process_id, got: %s", result)
	}
}

func TestLoadRuntimeNodeMap_FallsBackToReadOnlyExport(t *testing.T) {
	var srv *httptest.Server
	var requests []string
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode([]interface{}{map[string]interface{}{
				"obj_id": float64(123),
				"scheme": map[string]interface{}{"nodes": []interface{}{
					map[string]interface{}{
						"id": "exported-error", "title": "Failed", "obj_type": float64(2),
						"extra": `{"icon":"error"}`,
					},
				}},
			}})
			return
		}
		var body struct {
			Ops []map[string]interface{} `json:"ops"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if r.URL.Path == "/api/2/download" {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"request_proc": "ok",
				"ops": []interface{}{map[string]interface{}{
					"proc": "ok", "download_url": srv.URL + "/runtime-process.json",
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"request_proc": "error"})
	}))
	t.Cleanup(srv.Close)

	v := &Executor{
		Ctx: context.Background(), APIUrl: srv.URL, Token: "test-token",
		WorkspaceID: "workspace", ProcessID: 123, NodeIDMap: map[string]NodeInfo{},
	}
	if err := loadRuntimeNodeMap(v); err != nil {
		t.Fatal(err)
	}
	node, ok := v.NodeIDMap["exported-error"]
	if !ok || node.Type != 2 || node.Name != "Failed" || node.Icon != "error" {
		t.Fatalf("unexpected exported runtime node: %+v", v.NodeIDMap)
	}
	if got := strings.Join(requests, ","); got != "POST /api/2/json,POST /api/2/download,GET /runtime-process.json" {
		t.Fatalf("unexpected runtime metadata requests: %s", got)
	}
}

// A caller with run-only rights can be denied both node-metadata reads. The
// task must still be created — refusing here is the same regression the
// implicit deploy used to cause.
func TestHandleRunTask_CreatesTaskWhenNodeMetadataUnavailable(t *testing.T) {
	resetGlobals(t)
	var operations []string
	srv, _ := mockAPIServer(t, func(ops []map[string]interface{}) interface{} {
		if len(ops) != 1 {
			return map[string]interface{}{"request_proc": "error", "description": "unexpected operation count"}
		}
		obj, _ := ops[0]["obj"].(string)
		typ, _ := ops[0]["type"].(string)
		operations = append(operations, obj+":"+typ)
		switch obj {
		case "task":
			if typ == "create" {
				return map[string]interface{}{
					"request_proc": "ok",
					"ops":          []interface{}{map[string]interface{}{"proc": "ok"}},
				}
			}
			return map[string]interface{}{
				"request_proc": "ok",
				"ops": []interface{}{map[string]interface{}{
					"proc": "ok", "obj_id": "task-9", "node_id": "server-unknown",
					"data": map[string]interface{}{"result": "sent"},
				}},
			}
		default:
			// conv:list and the export fallback both denied.
			return map[string]interface{}{"request_proc": "error", "description": "Access denied"}
		}
	})
	setProjectAuth(t, srv.URL)

	dir := t.TempDir()
	t.Chdir(dir)
	path := filepath.Join(dir, "123_runonly.conv.json")
	if err := os.WriteFile(path, []byte(`{}`), 0644); err != nil {
		t.Fatal(err)
	}
	originalFirstPoll := runTaskFirstPollAfter
	originalPollEvery := runTaskPollEvery
	runTaskFirstPollAfter = time.Millisecond
	runTaskPollEvery = time.Millisecond
	t.Cleanup(func() {
		runTaskFirstPollAfter = originalFirstPoll
		runTaskPollEvery = originalPollEvery
	})

	result, isErr := handleRunTask(context.Background(), map[string]interface{}{
		"process_path": filepath.Base(path), "data": `{}`, "ref": "run-only", "wait_sec": 1,
	})
	if isErr {
		t.Fatalf("run-only task run reported an error: %s", result)
	}
	if !strings.Contains(result, "Task created") || !strings.Contains(result, "TaskRef: run-only") {
		t.Fatalf("unexpected degraded summary: %s", result)
	}
	if !strings.Contains(strings.Join(operations, ","), "task:create") {
		t.Fatalf("task was never created: %s", strings.Join(operations, ","))
	}
}

// ---- get-dashboard ---------------------------------------------------------

func TestHandleToolCall_GetDashboard_MissingArg(t *testing.T) {
	resetGlobals(t)
	result, isErr := handleToolCall(context.Background(), "get-dashboard", map[string]interface{}{})
	if !isErr {
		t.Error("expected isError=true when args missing")
	}
	_ = result
}

// ---- create-dashboard ------------------------------------------------------

func TestHandleToolCall_CreateDashboard_MissingArg(t *testing.T) {
	resetGlobals(t)
	result, isErr := handleToolCall(context.Background(), "create-dashboard", map[string]interface{}{})
	if !isErr {
		t.Error("expected isError=true when title missing")
	}
	_ = result
}

// deep_merge is the one boolean whose FALSE direction destroys data: it
// replaces nested objects wholesale. An unreadable value must be refused, not
// resolved to false the way an optional waiver flag is.
func TestHandleToolCall_ModifyTask_RefusesUnreadableDeepMerge(t *testing.T) {
	resetGlobals(t)
	// Called directly: the argument check runs before anything reaches the
	// network, and going through handleToolCall would only exercise auth.
	result, isErr := handleModifyTask(context.Background(), map[string]interface{}{
		"process_id": float64(123),
		"task_id":    "abc",
		"data":       `{"a":1}`,
		"deep_merge": "yes",
	})
	if !isErr {
		t.Fatalf("expected isError=true, got %q", result)
	}
	if !strings.Contains(result, "deep_merge") {
		t.Errorf("error should name deep_merge, got %q", result)
	}
}

// nodeStatServer records the ops of every get_node_stat request.
func nodeStatServer(t *testing.T) *[]map[string]interface{} {
	t.Helper()
	var got []map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Ops []map[string]interface{} `json:"ops"`
		}
		json.NewDecoder(r.Body).Decode(&body) //nolint:errcheck
		got = append(got, body.Ops...)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{ //nolint:errcheck
			"request_proc": "ok",
			"ops":          []interface{}{map[string]interface{}{"proc": "ok", "data": []interface{}{}}},
		})
	}))
	t.Cleanup(srv.Close)
	origAccount := accountURL
	accountURL = srv.URL
	t.Cleanup(func() { accountURL = origAccount })
	apiURL = srv.URL
	apiToken = "test-token"
	workspaceID = "1"
	stageID = 1
	return &got
}

// A quick look at a node has no natural period, so get-node-stat used to fail
// on a missing start for most first calls. Without bounds it covers the last
// 24 hours ending now; a given bound is used as is.
func TestHandleToolCall_GetNodeStat_DefaultPeriod(t *testing.T) {
	resetGlobals(t)
	ops := nodeStatServer(t)
	origNow := nodeStatNow
	nodeStatNow = func() int { return 1_800_000_000 }
	t.Cleanup(func() { nodeStatNow = origNow })

	cases := []struct {
		name             string
		args             map[string]interface{}
		wantStart, wantE float64
	}{
		{"no bounds", map[string]interface{}{}, 1_800_000_000 - 86400, 1_800_000_000},
		{"end only", map[string]interface{}{"end": float64(1_700_000_000)}, 1_700_000_000 - 86400, 1_700_000_000},
		{"start only", map[string]interface{}{"start": float64(1_799_000_000)}, 1_799_000_000, 1_800_000_000},
		{"both", map[string]interface{}{"start": float64(10), "end": float64(20)}, 10, 20},
	}
	for _, tc := range cases {
		*ops = nil
		tc.args["process_id"] = float64(123)
		tc.args["node_id"] = "aaaaaaaaaaaaaaaaaaaaaaaa"
		result, isErr := handleToolCall(context.Background(), "get-node-stat", tc.args)
		if isErr {
			t.Errorf("%s: get-node-stat failed: %s", tc.name, result)
			continue
		}
		if len(*ops) != 1 {
			t.Fatalf("%s: got %d ops, want 1", tc.name, len(*ops))
		}
		op := (*ops)[0]
		if op["start"] != tc.wantStart || op["end"] != tc.wantE {
			t.Errorf("%s: period = %v..%v, want %v..%v", tc.name, op["start"], op["end"], tc.wantStart, tc.wantE)
		}
	}

	result, isErr := handleToolCall(context.Background(), "get-node-stat", map[string]interface{}{
		"process_id": float64(123), "node_id": "aaaaaaaaaaaaaaaaaaaaaaaa",
		"start": float64(30), "end": float64(20),
	})
	if !isErr || !strings.Contains(result, "after end") {
		t.Errorf("start after end: got isErr=%v %q", isErr, result)
	}
}
