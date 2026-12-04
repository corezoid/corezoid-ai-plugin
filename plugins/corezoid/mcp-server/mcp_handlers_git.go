package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// resolveAndSaveStagePath finds the stage directory inside .git-context/ that
// matches the current Folder's stage_id, saves the relative path to the
// global gitStagePath and persists it to the current Folder in
// ~/.corezoid/config.json. Returns the path (empty string if not found or
// stage ID not set).
func resolveAndSaveStagePath() string {
	sid := func() int {
		authStateMu.RLock()
		defer authStateMu.RUnlock()
		return stageID
	}()

	if sid == 0 {
		logger.Warn("git-pull-context: stage_id not set — cannot resolve stage path")
		return ""
	}

	stagePath, err := findGitStagePath(gitContextDir(), sid)
	if err != nil {
		logger.Warn("git-pull-context: stage path search failed: %v", err)
		return ""
	}
	if stagePath == "" {
		logger.Warn("git-pull-context: stage %d not found in git context (not yet mirrored?)", sid)
		return ""
	}

	if err := UpdateCurrent(func(f *Folder) { f.GitStagePath = stagePath }); err != nil {
		logger.Warn("git-pull-context: could not persist git_stage_path to config: %v", err)
	}
	syncGlobalsFromCurrent()
	logger.Info("git-pull-context: stage path resolved → %s", stagePath)

	copyStageCLAUDEMD(gitContextDir(), stagePath, false)
	return stagePath
}

// copyStageCLAUDEMD copies CLAUDE.md from the stage directory inside
// .git-context/ to the project root (COREZOID_WORK_DIR / cwd).
// The mirror content is merged into the root file via injectMirrorBlock
// (the mirror-generated file carries its own corezoid-mirror markers), so
// any content a developer added to the root CLAUDE.md outside those markers
// survives instead of being clobbered by a blind overwrite. It reports whether
// the root CLAUDE.md was written. rebuildIndexFile says whether an existing
// process-index file is rebuilt now (after a pull or on a push) or left alone
// (the call before pull-folder downloads).
func copyStageCLAUDEMD(contextDir, stagePath string, rebuildIndexFile bool) bool {
	src := filepath.Join(contextDir, filepath.FromSlash(stagePath), "CLAUDE.md")
	data, err := os.ReadFile(src)
	if err != nil {
		if os.IsNotExist(err) {
			logger.Info("git-pull-context: no CLAUDE.md in stage yet (not mirrored or stage empty)")
		} else {
			logger.Warn("git-pull-context: could not read stage CLAUDE.md: %v", err)
		}
		return false
	}

	dst := filepath.Join(gitContextDir(), "..", "CLAUDE.md") // = cwd/CLAUDE.md
	dst = filepath.Clean(dst)

	var existing string
	if existingData, readErr := os.ReadFile(dst); readErr == nil {
		existing = string(existingData)
	}
	block := string(data)
	mode := processIndexMode()
	if mode != processIndexInline {
		// The mirror bot always appends the full process index; drop it unless
		// the index is wanted inline (the default). See processIndexMode.
		var stripped bool
		block, stripped = stripProcessIndex(block)
		if !stripped {
			logger.Warn("git-pull-context: process_index is %s but no process-index section was found in the mirror CLAUDE.md; left as is", mode)
		}
		if mode == processIndexFile {
			block = addProcessIndexPointer(block)
		}
	}
	merged := injectMirrorBlock(existing, block)

	if err := os.WriteFile(dst, []byte(merged), 0644); err != nil {
		logger.Warn("git-pull-context: could not write CLAUDE.md to project root: %v", err)
		return false
	}
	// resolveAndSaveStagePath calls this before pull-folder downloads anything
	// (rebuildIndexFile false): rescanning the old files then would be thrown
	// away by the rebuild after the download, so an index file that already
	// exists is left for it. A missing one is written, other modes clean up.
	root := filepath.Dir(dst)
	if _, statErr := os.Stat(filepath.Join(root, filepath.FromSlash(processIndexRelPath))); rebuildIndexFile || mode != processIndexFile || statErr != nil {
		refreshProcessIndexFile(mode, root)
	}
	logger.Info("git-pull-context: CLAUDE.md copied to project root (%d bytes)", len(merged))
	return true
}

// resolveGitURL returns the current Folder's git_url, deriving it from
// account_url if not already set. Persists the derived URL to
// ~/.corezoid/config.json so it survives across server restarts. Returns
// ("", false) on any failure — caller silently skips.
func resolveGitURL() (string, bool) {
	gURL, _, _, _, acctURL := gitConfigSnapshot()
	if gURL != "" {
		return gURL, true
	}

	derived, err := deriveGitURL(acctURL)
	if err != nil {
		logger.Warn("git-pull-context: cannot derive git_url from account_url %q: %v", acctURL, err)
		return "", false
	}

	if err := UpdateCurrent(func(f *Folder) { f.GitURL = derived }); err != nil {
		logger.Warn("git-pull-context: could not persist git_url to config: %v", err)
	}
	syncGlobalsFromCurrent()
	logger.Info("git-pull-context: derived git_url=%s", derived)
	return derived, true
}

// resolveProjectID returns the numeric project ID that owns the current
// stage, needed to build the project-level git mirror clone URL
// (c-<companyID>-p-<projectID>). Delegates to resolveAndCacheProjectID (see
// main.go) — the same in-memory cache used by push-process's
// auto-snapshot and pull-folder's pre-warm, so the git-context and process
// paths never resolve or persist project_id independently.
// Returns 0 if stage_id is unset on the current Folder or resolution fails —
// callers treat 0 as "cannot build the project-level mirror repo URL yet"
// and fall back to local mode.
func resolveProjectID(ctx context.Context) int {
	pid, _ := resolveAndCacheProjectID(NewValidator(ctx, 0))
	return pid
}

// syncGitContext derives git_url (best-effort), pulls/clones/reconnects
// .git-context/ via gitPullContext, and resolves+saves the current stage path.
// It's the single sequence shared by ensureGitContext (pull-folder's best-effort
// caller) and handleGitPullContext (the explicit MCP tool) — a fix to this
// sequence only has to be made once instead of kept in lockstep across both.
func syncGitContext(ctx context.Context) (msg, stagePath string, err error) {
	// Best-effort URL derivation — gitPullContext handles all credential combinations:
	//   GIT_URL + API_LOGIN + API_SECRET all present → try online, fallback to local on error
	//   any of the three missing              → go straight to local mode
	resolveGitURL()

	msg, err = gitPullContext(ctx)
	if err != nil {
		return "", "", err
	}

	stagePath = resolveAndSaveStagePath()
	return msg, stagePath, nil
}

// ensureGitContext tries to sync .git-context/ before pull-folder downloads
// processes. It falls back to local mode if Gitea is unreachable.
// Never returns an error — on total failure it logs a warning and returns false.
func ensureGitContext(ctx context.Context) bool {
	_, _, _, gCompany, _ := gitConfigSnapshot()

	if gCompany == "" {
		logger.Warn("git-pull-context: workspace_id not set on current Folder — skipping git context entirely")
		return false
	}

	msg, _, err := syncGitContext(ctx)
	if err != nil {
		logger.Warn("git-pull-context: %v — continuing without git context", err)
		return false
	}
	logger.Info("git-pull-context: %s", msg)
	return true
}

// regenerateLocalCLAUDEMDIfNeeded regenerates CLAUDE.md from local .conv.json
// files when running in offline / local mode. Called after pull-folder so the
// process list is fresh. In online mode the mirror CLAUDE.md is authoritative and
// only the process-index file is refreshed.
func regenerateLocalCLAUDEMDIfNeeded(ctx context.Context) bool {
	contextDir := gitContextDir()
	if _, err := os.Stat(filepath.Join(contextDir, ".git")); err != nil {
		return false // no .git-context at all — git was completely skipped
	}
	if !isLocalOnlyContext(ctx, contextDir) {
		// Online mode: the mirror bot owns CLAUDE.md. Re-apply the folder's
		// setting to the root copy of it, which also refreshes the index file,
		// so a push after a change of process_index does not leave the old
		// index in CLAUDE.md until the next pull-folder.
		if sp := gitStagePathSnapshot(); sp != "" {
			return copyStageCLAUDEMD(contextDir, sp, true)
		}
		refreshProcessIndexFile(processIndexMode(), filepath.Clean(filepath.Join(contextDir, "..")))
		return false
	}
	sp := gitStagePathSnapshot()
	if sp == "" {
		return false
	}
	if err := generateLocalCLAUDEMD(ctx, sp); err != nil {
		logger.Warn("git-pull-context: local CLAUDE.md generation failed: %v", err)
		return false
	}
	return true
}

// handleGitPullContext is the MCP tool handler for "git-pull-context".
// Surfaces errors to the caller; derives git_url automatically.
func handleGitPullContext(ctx context.Context, args map[string]interface{}) (string, bool) {
	_, _, _, gCompany, _ := gitConfigSnapshot()

	if gCompany == "" {
		return "Error: workspace_id not set on the current Folder. Run the 'login' tool first to select a workspace.", true
	}

	msg, stagePath, err := syncGitContext(ctx)
	if err != nil {
		return fmt.Sprintf("Error: %v", err), true
	}
	if stagePath != "" {
		msg += fmt.Sprintf("\nStage path: %s", stagePath)
		msg += "\n" + describeStageDocs(gitContextDir(), stagePath)
	}
	return msg, false
}

// describeStageDocs reports which _ext/docs/ files exist in the stage, so the
// caller reads only those instead of probing the standard set one by one —
// on a new stage every probe failed with "file not found".
func describeStageDocs(contextDir, stagePath string) string {
	docsRel := stagePath + "/_ext/docs"
	entries, err := os.ReadDir(filepath.Join(contextDir, filepath.FromSlash(docsRel)))
	var files []string
	if err == nil {
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".md") {
				files = append(files, e.Name())
			}
		}
	}
	if len(files) == 0 {
		return fmt.Sprintf("Context docs (%s/): none yet — first use, nothing to read; create files with update-context-file when there is content to record.", docsRel)
	}
	return fmt.Sprintf("Context docs (%s/): %s — read only these; any file not listed does not exist yet.",docsRel, strings.Join(files, ", "))
}

// gitPushCommitMessage returns the commit message of a git-push-context call.
// "message" is accepted as an alias for "commit_message": it is the name
// models expect from git, and rejecting it cost every push a failed call.
// commit_message wins when both are given.
func gitPushCommitMessage(args map[string]interface{}) string {
	if s, _ := args["commit_message"].(string); s != "" {
		return s
	}
	s, _ := args["message"].(string)
	return s
}

// handleGitPushContext is the MCP tool handler for "git-push-context".
func handleGitPushContext(ctx context.Context, args map[string]interface{}) (string, bool) {
	msg, err := gitPushContext(ctx, gitPushCommitMessage(args))
	if err != nil {
		return fmt.Sprintf("Error: %v", err), true
	}

	// In local mode: after committing _ext/docs/ changes, rebuild CLAUDE.md so
	// Developer Notes (from _ext/docs/*.md) are visible without a full pull-folder.
	regenerateLocalCLAUDEMDIfNeeded(ctx)

	return msg, false
}

// handleReadContextFile reads a file from .git-context/ and returns its content.
func handleReadContextFile(ctx context.Context, args map[string]interface{}) (string, bool) {
	relPath, err := strArg(args, "path")
	if err != nil {
		return "Error: " + err.Error(), true
	}

	targetDir := gitContextDir()
	fullPath := filepath.Join(targetDir, filepath.FromSlash(relPath))

	// Prevent path traversal outside .git-context/.
	if !strings.HasPrefix(fullPath, targetDir+string(os.PathSeparator)) && fullPath != targetDir {
		return "Error: path escapes .git-context/ directory", true
	}

	data, err := os.ReadFile(fullPath)
	if err != nil {
		return fmt.Sprintf("Error reading %s: %v", relPath, err), true
	}
	return string(data), false
}

// handleUpdateContextFile writes or appends content to a file inside _ext/.
func handleUpdateContextFile(ctx context.Context, args map[string]interface{}) (string, bool) {
	relPath, err := strArg(args, "path")
	if err != nil {
		return "Error: " + err.Error(), true
	}
	content, err := strArg(args, "content")
	if err != nil {
		return "Error: " + err.Error(), true
	}
	mode, _ := args["mode"].(string)
	if mode == "" {
		mode = "replace"
	}

	// Validate that the path resolves to an _ext/ directory.
	// Accepted forms:
	//   _ext/docs/context.md                                         (workspace-root _ext/)
	//   projects/123_Foo/stages/456_Bar/_ext/docs/context.md        (stage _ext/)
	clean := filepath.ToSlash(filepath.Clean(relPath))
	isExtPath := strings.HasPrefix(clean, "_ext/") || strings.Contains(clean, "/_ext/")
	if !isExtPath {
		return "Error: update-context-file can only write to _ext/ paths (e.g. _ext/docs/context.md or projects/.../stages/.../_ext/docs/context.md)", true
	}

	targetDir := gitContextDir()
	fullPath := filepath.Join(targetDir, filepath.FromSlash(relPath))

	// C1: containment guard — same as handleReadContextFile.
	// filepath.Join already cleans ".." but we must still verify the result stays
	// inside .git-context/ so a path like "../_ext/evil" cannot escape.
	if !strings.HasPrefix(fullPath, targetDir+string(os.PathSeparator)) {
		return "Error: path escapes .git-context/ directory", true
	}

	if err := os.MkdirAll(filepath.Dir(fullPath), 0755); err != nil {
		return fmt.Sprintf("Error creating directory for %s: %v", relPath, err), true
	}

	var flag int
	switch mode {
	case "append":
		flag = os.O_CREATE | os.O_WRONLY | os.O_APPEND
	default:
		flag = os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	}

	f, err := os.OpenFile(fullPath, flag, 0644)
	if err != nil {
		return fmt.Sprintf("Error opening %s: %v", relPath, err), true
	}
	defer f.Close()

	if _, err := f.WriteString(content); err != nil {
		return fmt.Sprintf("Error writing %s: %v", relPath, err), true
	}

	return fmt.Sprintf("Written to %s (mode=%s)", relPath, mode), false
}

// handleSetProcessIndex is the MCP tool handler for "set-process-index". It
// saves how the process index is written into CLAUDE.md as process_index on the
// current folder's config entry, through UpdateCurrent (config lock, atomic
// write, no other field read or returned), and re-applies it right away when
// there is something to re-apply it to.
func handleSetProcessIndex(ctx context.Context, args map[string]interface{}) (string, bool) {
	raw := optStrArg(args, "mode")
	if raw == "" {
		return fmt.Sprintf("Current process-index mode: %s (set mode to inline, file or off).", processIndexMode()), false
	}
	mode, ok := parseProcessIndexMode(raw)
	if !ok {
		return fmt.Sprintf("Error: mode %q is not one of inline, file, off.", raw), true
	}
	if Current() == nil {
		// UpdateCurrent would create a bare entry; a folder that never logged in
		// has nothing to configure yet.
		return "Error: this folder has no entry in ~/.corezoid/config.json. Run the 'login' tool first.", true
	}
	if err := UpdateCurrent(func(f *Folder) { f.ProcessIndex = mode }); err != nil {
		return fmt.Sprintf("Error: cannot save to ~/.corezoid/config.json: %v", err), true
	}
	if regenerateLocalCLAUDEMDIfNeeded(ctx) {
		return fmt.Sprintf("Process index mode for this folder: %s. CLAUDE.md updated.", mode), false
	}
	return fmt.Sprintf("Process index mode for this folder: %s. Saved, but CLAUDE.md was not regenerated "+
		"(no git context or stage path yet); it applies on the next pull-folder.", mode), false
}
