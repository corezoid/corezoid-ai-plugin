package main

import (
	"context"
	"strings"
	"testing"
)

// stageMismatchPush describes one push of a deployed process (#123) while the
// session is on stage 20 and `show conv` reports the process in convStage
// (project 11).
type stageMismatchPush struct {
	snapDesc        string // CreateSnapshot error text; "" lets the snapshot succeed
	convStage       int
	immutableStage  int // `show stage` reports this stage id as immutable
	allowNoSnapshot bool
}

// run returns the push result, whether it is an error, whether nodes were
// written, and the stage_id/project_id of the last CreateSnapshot op.
func (c stageMismatchPush) run(t *testing.T) (result string, isErr, pushed bool, snapStage, snapProject int) {
	t.Helper()
	resetGlobals(t)
	t.Cleanup(resetSnapshotSupportCache)
	name := writeDeployedConv(t)

	srv, _ := mockAPIServer(t, func(ops []map[string]interface{}) interface{} {
		op := ops[0]
		typ, _ := op["type"].(string)
		obj, _ := op["obj"].(string)
		switch {
		case typ == "list" && obj == "snapshots":
			return wrapOp(map[string]interface{}{"proc": "ok", "list": []interface{}{}})
		case typ == "create" && obj == "snapshot":
			snapStage = toInt(op["stage_id"])
			snapProject = toInt(op["project_id"])
			if c.snapDesc != "" {
				return wrapOp(map[string]interface{}{"proc": "error", "description": c.snapDesc})
			}
			return wrapOp(map[string]interface{}{"proc": "ok", "obj_id": 77, "version": 5})
		case typ == "list" && obj == "conv":
			return wrapOp(deployedProcessOp())
		case typ == "show" && obj == "conv":
			return wrapOp(map[string]interface{}{"proc": "ok", "obj_id": 123, "status": "active", "stage_id": c.convStage, "project_id": 11})
		case typ == "show" && obj == "stage":
			immutable := c.immutableStage != 0 && toInt(op["obj_id"]) == c.immutableStage
			return wrapOp(map[string]interface{}{"proc": "ok", "immutable": immutable, "title": "develop", "short_name": "dev"})
		case typ == "create" && obj == "node":
			pushed = true
			results := make([]interface{}, len(ops))
			for i, nodeOp := range ops {
				localID, _ := nodeOp["id"].(string)
				results[i] = map[string]interface{}{"proc": "ok", "id": localID, "obj_id": localID}
			}
			return map[string]interface{}{"request_proc": "ok", "ops": results}
		}
		return okResponse(ops)
	})
	setProjectAuth(t, srv.URL)
	stageID = 20
	cachedProjectID = 10

	result, isErr = handlePushProcess(context.Background(), map[string]interface{}{
		"process_path":      name,
		"adopt_existing":    true,
		"allow_no_snapshot": c.allowNoSnapshot,
	})
	return result, isErr, pushed, snapStage, snapProject
}

// pushWithFailingSnapshot pushes a deployed process while CreateSnapshot fails
// with snapDesc and `show conv` reports the process in convStage.
func pushWithFailingSnapshot(t *testing.T, snapDesc string, convStage int, allowNoSnapshot bool) (string, bool, bool) {
	t.Helper()
	result, isErr, pushed, _, _ := stageMismatchPush{snapDesc: snapDesc, convStage: convStage, allowNoSnapshot: allowNoSnapshot}.run(t)
	return result, isErr, pushed
}

// Regression of #244 (issue #301): a process that lives in another stage than
// the session was blocked at the pre-push snapshot, leaving a manual session
// switch or allow_no_snapshot as the only ways out. The snapshot must go to the
// process's own stage and project, and the push must proceed.
func TestHandlePushProcess_SnapshotTakenInProcessStage(t *testing.T) {
	result, isErr, pushed, snapStage, snapProject := stageMismatchPush{convStage: 30}.run(t)
	if isErr || !pushed {
		t.Fatalf("push of a process from another stage must succeed (pushed=%v):\n%s", pushed, result)
	}
	if snapStage != 30 || snapProject != 11 {
		t.Errorf("snapshot went to stage %d / project %d, want the process's stage 30 / project 11", snapStage, snapProject)
	}
	for _, want := range []string{"Snapshot created before push", "lives in stage 30", "session stage was not changed"} {
		if !strings.Contains(result, want) {
			t.Errorf("result missing %q:\n%s", want, result)
		}
	}
}

// The session stage is unchanged when the process lives there: no extra note.
func TestHandlePushProcess_SnapshotSameStageNoRetargetNote(t *testing.T) {
	result, isErr, pushed, snapStage, snapProject := stageMismatchPush{convStage: 20}.run(t)
	if isErr || !pushed {
		t.Fatalf("push must succeed (pushed=%v):\n%s", pushed, result)
	}
	if snapStage != 20 || snapProject != 10 {
		t.Errorf("snapshot went to stage %d / project %d, want session stage 20 / project 10", snapStage, snapProject)
	}
	if strings.Contains(result, "lives in stage") {
		t.Errorf("same-stage push must not carry a retarget note:\n%s", result)
	}
}

// When the snapshot fails in the process's own stage, allow_no_snapshot is
// judged against that stage, not the session's: an immutable process stage
// refuses the waiver even though the session stage is mutable.
func TestHandlePushProcess_SnapshotWaiverJudgedOnProcessStage(t *testing.T) {
	result, isErr, pushed, snapStage, _ := stageMismatchPush{snapDesc: "Internal server error", convStage: 30, immutableStage: 30, allowNoSnapshot: true}.run(t)
	if !isErr || pushed {
		t.Fatalf("waiver on an immutable process stage must be refused (pushed=%v):\n%s", pushed, result)
	}
	if snapStage != 30 {
		t.Errorf("snapshot went to stage %d, want 30", snapStage)
	}
	if !strings.Contains(result, "not accepted here") {
		t.Errorf("result must refuse the waiver by target policy:\n%s", result)
	}
}

func TestHandlePushProcess_SnapshotCompanyMismatchNotBlamedOnAPI(t *testing.T) {
	result, isErr, _ := pushWithFailingSnapshot(t, "Company mismatch: conv 123 belongs to company i999000111", 20, false)
	if !isErr {
		t.Fatalf("expected the push to be blocked, got:\n%s", result)
	}
	for _, want := range []string{"different workspace", `workspace_id="i999000111"`, "not a transient API failure"} {
		if !strings.Contains(result, want) {
			t.Errorf("result missing %q:\n%s", want, result)
		}
	}
	if strings.Contains(result, "re-run with allow_no_snapshot=true") {
		t.Errorf("a workspace mismatch must not suggest the waiver:\n%s", result)
	}
}

func TestHandlePushProcess_SnapshotNotInStageNamesLogin(t *testing.T) {
	result, isErr, _ := pushWithFailingSnapshot(t, "Object is not in stage", 0, false)
	if !isErr {
		t.Fatalf("expected the push to be blocked, got:\n%s", result)
	}
	for _, want := range []string{"not in the session's stage 20", "list-stages", "call login"} {
		if !strings.Contains(strings.ToLower(result), strings.ToLower(want)) {
			t.Errorf("result missing %q:\n%s", want, result)
		}
	}
}

// When the process is in the session's stage, the failure is not a location
// problem and keeps the existing retry/waiver advice.
func TestHandlePushProcess_SnapshotFailureSameStageKeepsWaiverAdvice(t *testing.T) {
	result, isErr, _ := pushWithFailingSnapshot(t, "Internal server error", 20, false)
	if !isErr || !strings.Contains(result, "allow_no_snapshot=true") || strings.Contains(result, "lives in stage") {
		t.Fatalf("same-stage failure should keep the waiver advice:\n%s", result)
	}
}
