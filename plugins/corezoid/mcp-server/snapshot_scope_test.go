package main

import (
	"context"
	"strings"
	"testing"
)

// snapshotStageServer mocks a process that lives in convStage (0 = show conv
// returns nothing usable). Snapshot ops sent with any stage other than
// acceptStage are refused with the platform's stage-mismatch error.
func snapshotStageServer(t *testing.T, convStage, acceptStage int) {
	t.Helper()
	resetGlobals(t)
	t.Cleanup(resetSnapshotSupportCache)
	srv, _ := mockAPIServer(t, func(ops []map[string]interface{}) interface{} {
		op := ops[0]
		typ, _ := op["type"].(string)
		obj, _ := op["obj"].(string)
		if obj == "snapshot" || obj == "snapshots" {
			if st, _ := op["stage_id"].(float64); int(st) != acceptStage {
				return wrapOp(map[string]interface{}{"proc": "error", "description": "Object stage does not match request stage"})
			}
			if typ == "list" {
				return wrapOp(map[string]interface{}{"proc": "ok", "list": []interface{}{
					map[string]interface{}{"obj_id": float64(7), "version": float64(1), "title": "before change"},
				}})
			}
			return wrapOp(map[string]interface{}{"proc": "ok", "obj_id": float64(7), "version": float64(2)})
		}
		if typ == "show" && obj == "conv" && convStage != 0 {
			return wrapOp(map[string]interface{}{"proc": "ok", "obj_id": 123, "status": "active", "stage_id": convStage, "project_id": 31})
		}
		return okResponse(ops)
	})
	setProjectAuth(t, srv.URL)
	stageID = 20
	cachedProjectID = 10
	t.Chdir(t.TempDir())
}

// A process id from another stage than the login used to fail with the raw
// stage-mismatch error: the snapshot calls must use the process's own stage.
func TestSnapshots_ProcessIDInOtherStageUsesProcessStage(t *testing.T) {
	snapshotStageServer(t, 30, 30)
	args := map[string]interface{}{"process_id": float64(123), "title": "t"}

	result, isErr := handleCreateSnapshot(context.Background(), args)
	if isErr || !strings.Contains(result, "Snapshot created") {
		t.Fatalf("create-snapshot should use the process's stage 30, got:\n%s", result)
	}
	result, isErr = handleListSnapshots(context.Background(), map[string]interface{}{"process_id": float64(123)})
	if isErr || !strings.Contains(result, "before change") {
		t.Fatalf("list-snapshots should use the process's stage 30, got:\n%s", result)
	}
}

// When the process cannot be located, a stage refusal must say what is wrong
// and how to fix it rather than pass the raw API text through alone.
func TestSnapshots_StageMismatchUnknownStageExplainsFix(t *testing.T) {
	snapshotStageServer(t, 0, 30)
	result, isErr := handleListSnapshots(context.Background(), map[string]interface{}{"process_id": float64(123)})
	if !isErr {
		t.Fatalf("expected an error, got:\n%s", result)
	}
	for _, want := range []string{"does not match request stage", "session's stage 20", "list-stages", "login with stage_id="} {
		if !strings.Contains(result, want) {
			t.Errorf("result missing %q:\n%s", want, result)
		}
	}
}

// If the process's stage is known but the server still refuses, the message
// names both stages and the login that fixes it.
func TestSnapshots_StageMismatchKnownStageNamesBoth(t *testing.T) {
	snapshotStageServer(t, 30, 99)
	result, isErr := handleCreateSnapshot(context.Background(), map[string]interface{}{"process_id": float64(123), "title": "t"})
	if !isErr {
		t.Fatalf("expected an error, got:\n%s", result)
	}
	for _, want := range []string{"lives in stage 30", "session is on stage 20", "login with stage_id=30"} {
		if !strings.Contains(result, want) {
			t.Errorf("result missing %q:\n%s", want, result)
		}
	}
}
