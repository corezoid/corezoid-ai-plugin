package main

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// handleCreateSnapshot manually creates a snapshot for the given process.
func handleCreateSnapshot(ctx context.Context, args map[string]interface{}) (string, bool) {
	procID, filePath, errMsg := resolveProcessID(args, "process_path", "process_id")
	if errMsg != "" {
		return errMsg, true
	}

	title, _ := args["title"].(string)
	if title == "" {
		name := fmt.Sprintf("process %d", procID)
		if filePath != "" {
			name = extractProcessNameFromPath(filePath)
		}
		title = fmt.Sprintf("manual snapshot %s %s", name, time.Now().UTC().Format("2006-01-02 15:04"))
	}

	v := NewValidator(ctx, procID)
	sc, errMsg := resolveSnapshotScope(v, procID)
	if errMsg != "" {
		return errMsg, true
	}

	// Environments without the snapshot feature must not be asked to create one:
	// the probe answers from cache after the first call, so this costs nothing
	// on installations that do support snapshots.
	if !snapshotsSupported(v, procID, sc.projectID, sc.stageID) {
		return snapshotUnsupportedMessage, true
	}

	objID, version, err := v.CreateSnapshot(procID, sc.projectID, sc.stageID, title)
	if err != nil {
		return snapshotCallError("creating snapshot", v, procID, sc, err), true
	}

	result := fmt.Sprintf("Snapshot created: version %d (obj_id=%d) — %q", version, objID, title)
	if sc.inOtherStage(v) {
		result += fmt.Sprintf(" in stage %d, where process #%d lives (the session is on stage %d)", sc.stageID, procID, v.StageID)
	}
	if sc.notice != "" {
		result += " " + sc.notice
	}
	return result, false
}

// handleListSnapshots returns all snapshots for the given process.
func handleListSnapshots(ctx context.Context, args map[string]interface{}) (string, bool) {
	procID, _, errMsg := resolveProcessID(args, "process_path", "process_id")
	if errMsg != "" {
		return errMsg, true
	}

	v := NewValidator(ctx, procID)
	sc, scopeErr := resolveSnapshotScope(v, procID)
	if scopeErr != "" {
		return scopeErr, true
	}

	if !snapshotsSupported(v, procID, sc.projectID, sc.stageID) {
		return snapshotUnsupportedMessage, true
	}

	snapshots, err := v.ListSnapshots(procID, sc.projectID, sc.stageID)
	if err != nil {
		return snapshotCallError("listing snapshots", v, procID, sc, err), true
	}

	if len(snapshots) == 0 {
		return "No snapshots found for this process.", false
	}

	b, _ := json.MarshalIndent(snapshots, "", "  ")
	return string(b), false
}

// handleDeleteSnapshot removes a snapshot by obj_id.
func handleDeleteSnapshot(ctx context.Context, args map[string]interface{}) (string, bool) {
	procID, _, errMsg := resolveProcessID(args, "process_path", "process_id")
	if errMsg != "" {
		return errMsg, true
	}

	objID, err := intArg(args, "snapshot_id")
	if err != nil {
		return "Error: " + err.Error(), true
	}

	v := NewValidator(ctx, procID)
	sc, scopeErr := resolveSnapshotScope(v, procID)
	if scopeErr != "" {
		return scopeErr, true
	}

	// Reading or adding a snapshot in another stage is harmless; deleting one
	// destroys a rollback point, possibly a production one, so it needs a login
	// to that stage.
	if sc.inOtherStage(v) {
		return fmt.Sprintf("Error: snapshot %d was not deleted: process #%d lives in stage %d, but the session is on stage %d. Deleting a snapshot cannot be undone, so it is only allowed from the process's own stage. If the user confirms the deletion, call login with stage_id=%d, then retry.", objID, procID, sc.stageID, v.StageID, sc.stageID), true
	}

	if !snapshotsSupported(v, procID, sc.projectID, sc.stageID) {
		return snapshotUnsupportedMessage, true
	}

	if err := v.DeleteSnapshot(objID, procID, sc.projectID, sc.stageID); err != nil {
		return snapshotCallError("deleting snapshot", v, procID, sc, err), true
	}

	return fmt.Sprintf("Snapshot %d deleted.", objID), false
}

// handleGetSnapshot returns the nodes of a specific snapshot for diff comparison.
func handleGetSnapshot(ctx context.Context, args map[string]interface{}) (string, bool) {
	procID, _, errMsg := resolveProcessID(args, "process_path", "process_id")
	if errMsg != "" {
		return errMsg, true
	}

	objID, err := intArg(args, "snapshot_id")
	if err != nil {
		return "Error: " + err.Error(), true
	}

	v := NewValidator(ctx, procID)
	sc, scopeErr := resolveSnapshotScope(v, procID)
	if scopeErr != "" {
		return scopeErr, true
	}

	if !snapshotsSupported(v, procID, sc.projectID, sc.stageID) {
		return snapshotUnsupportedMessage, true
	}

	nodes, err := v.GetSnapshot(objID, procID, sc.projectID, sc.stageID)
	if err != nil {
		return snapshotCallError("getting snapshot", v, procID, sc, err), true
	}

	b, _ := json.MarshalIndent(nodes, "", "  ")
	return string(b), false
}

// snapshotScope is the project and stage a snapshot call for one process is
// sent with.
type snapshotScope struct {
	projectID int
	stageID   int
	// processStage is the stage the server reports for the process, or 0 when
	// the process could not be shown.
	processStage int
	notice       string
}

// inOtherStage reports whether the process is known to live in a stage other
// than the session's.
func (sc snapshotScope) inOtherStage(v *Executor) bool {
	return sc.processStage != 0 && sc.processStage != v.StageID
}

// resolveSnapshotScope picks the project and stage of the process itself
// rather than those of the current login. Snapshots are scoped by
// project+stage, and a process id can name a process in any stage of the
// workspace: sending the session's stage for a process that lives elsewhere
// made the API refuse with a bare stage-mismatch error. When the process
// cannot be shown, the session's stage and cached project are used as before.
func resolveSnapshotScope(v *Executor, procID int) (snapshotScope, string) {
	if info, err := v.ShowProcessLifecycle(procID); err == nil {
		processStage := info.StageID
		if processStage == 0 || processStage == v.StageID {
			return sessionSnapshotScope(v, processStage)
		}
		sc := snapshotScope{projectID: info.ProjectID, stageID: processStage, processStage: processStage}
		if sc.projectID == 0 {
			sc.projectID = v.GetProjectIDByStageID(info.StageID)
		}
		if sc.projectID == 0 {
			return sc, fmt.Sprintf("Error: process #%d lives in stage %d, but the project of that stage could not be resolved (the session is on stage %d). Call login with stage_id=%d, then retry.", procID, info.StageID, v.StageID, info.StageID)
		}
		return sc, ""
	}
	return sessionSnapshotScope(v, 0)
}

// sessionSnapshotScope is the scope of the current login: its stage and cached
// project.
func sessionSnapshotScope(v *Executor, processStage int) (snapshotScope, string) {
	projectID, notice := resolveAndCacheProjectID(v)
	if projectID == 0 {
		return snapshotScope{}, "Error: could not resolve project_id. Ensure stage_id is configured for this folder (run the 'login' tool)."
	}
	return snapshotScope{projectID: projectID, stageID: v.StageID, processStage: processStage, notice: notice}, ""
}

// snapshotCallError turns a failed snapshot call into a message that says why
// it failed and how to fix it when the cause is the process's location (a
// different stage or workspace than the session), instead of passing the raw
// API refusal through.
func snapshotCallError(what string, v *Executor, procID int, sc snapshotScope, err error) string {
	msg := fmt.Sprintf("Error %s: %v", what, err)
	errText := strings.ToLower(err.Error())
	if reCompanyMismatch.MatchString(err.Error()) || !strings.Contains(errText, "stage") {
		// A workspace mismatch already carries checkError's hint; anything
		// else is not about the location and keeps the raw message.
		return msg
	}
	if sc.processStage != 0 {
		// The request already carried the process's own stage, so a login to it
		// would send the same request again.
		return msg + fmt.Sprintf("\nHint: process #%d lives in stage %d and the request was sent with that stage, so logging in to another stage will not help. Check that the current account has access to stage %d.", procID, sc.processStage, sc.processStage)
	}
	return msg + fmt.Sprintf("\nHint: the request was sent with the session's stage %d, and the stage of process #%d could not be read. If the process lives in another stage, find it with cz-structure list-stages, call login with stage_id=<that stage>, then retry.", v.StageID, procID)
}

// extractProcessNameFromPath returns the human-readable name from a conv.json filename.
// "379055_Escalation.conv.json" → "Escalation"
func extractProcessNameFromPath(filePath string) string {
	base := filepath.Base(filePath)
	name := strings.TrimSuffix(base, ".conv.json")
	if idx := strings.Index(name, "_"); idx >= 0 {
		name = name[idx+1:]
	}
	return name
}
