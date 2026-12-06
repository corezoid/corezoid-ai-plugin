package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

const (
	mirrorBeginMarker = "<!-- BEGIN corezoid-mirror (auto-generated, do not edit inside) -->"
	mirrorEndMarker   = "<!-- END corezoid-mirror -->"
)

// claudeMDMu serialises the read-merge-write of the project-root CLAUDE.md
// (and the stage copy and process-index file written with it) in
// copyStageCLAUDEMD, generateLocalCLAUDEMD and the bare index refresh. Tool
// calls run in their own goroutines, and parallel pushes each regenerate it: a
// merge that read the file while another call had it half written would drop
// the developer's notes outside the mirror markers. Not reentrant — none of
// these calls another while holding it.
var claudeMDMu sync.Mutex

// writeRootCLAUDEMD replaces the project-root CLAUDE.md atomically, so a
// concurrent reader (the next merge, or the client loading it) sees the old or
// the new file and never a truncated one. A symlinked CLAUDE.md (often to
// AGENTS.md) is written through to its target: renaming over the link itself
// would turn it into a plain file and silently cut the link.
func writeRootCLAUDEMD(path string, data []byte) error {
	if target, err := filepath.EvalSymlinks(path); err == nil {
		path = target
	}
	return writeFileAtomically(path, data, 0o644)
}

// isLocalOnlyContext returns true when .git-context/.git exists but has no
// remote configured — i.e. the plugin is running in offline / local mode.
func isLocalOnlyContext(ctx context.Context, contextDir string) bool {
	out, err := runGit(ctx, contextDir, "remote", "-v")
	return err == nil && strings.TrimSpace(out) == ""
}

// detectStageName scans workDir for a directory whose name starts with
// "<stageID>_" and ends with ".stage", ".folder", or ".project" and returns
// the part between them (e.g. "1511196_develop.stage" → "develop").
// Falls back to the numeric stage ID as a string if nothing is found.
func detectStageName(workDir string, stageID int) string {
	prefix := fmt.Sprintf("%d_", stageID)
	entries, _ := os.ReadDir(workDir)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		for _, sfx := range []string{".stage", ".folder", ".project"} {
			if strings.HasSuffix(name, sfx) {
				// "<stageID>_<name>.stage" → "<name>"
				return name[len(prefix) : len(name)-len(sfx)]
			}
		}
	}
	return fmt.Sprintf("%d", stageID)
}

// initLocalGitContext creates (or ensures) the .git-context/ structure for
// local / offline mode:
//   - stages/<stageID>_<name>/_ext/docs/
//   - git init (if not already present)
//   - an initial empty commit so git-stash works later
//
// Returns the relative stage path (e.g. "stages/1511196_develop").
func initLocalGitContext(ctx context.Context) (string, error) {
	sid := func() int {
		authStateMu.RLock()
		defer authStateMu.RUnlock()
		return stageID
	}()
	if sid == 0 {
		return "", fmt.Errorf("stage_id not set on current Folder")
	}

	workDir, _ := os.Getwd()
	stageName := detectStageName(workDir, sid)
	stagePath := fmt.Sprintf("stages/%d_%s", sid, stageName)
	contextDir := gitContextDir()

	// Create directory structure.
	extDocsDir := filepath.Join(contextDir, filepath.FromSlash(stagePath), "_ext", "docs")
	if err := os.MkdirAll(extDocsDir, 0755); err != nil {
		return "", fmt.Errorf("cannot create local context dirs: %w", err)
	}

	gitDir := filepath.Join(contextDir, ".git")
	if _, err := os.Stat(gitDir); err != nil {
		// Fresh init.
		if out, err := runGit(ctx, contextDir, "init"); err != nil {
			return "", fmt.Errorf("git init failed: %s", out)
		}
		// Configure a local identity so commits work on unconfigured machines.
		runGit(ctx, contextDir, "config", "user.email", "corezoid-plugin@local") //nolint:errcheck
		runGit(ctx, contextDir, "config", "user.name", "Corezoid Plugin")        //nolint:errcheck
		// Empty initial commit so there's always a HEAD to diff/branch/reset against.
		if out, err := runGit(ctx, contextDir, "commit", "--allow-empty", "-m", "init: local git context"); err != nil {
			return "", fmt.Errorf("initial commit failed: %s", out)
		}
		if err := ensureGitignoreEntry(workDir, ".git-context/"); err != nil {
			logger.Warn("git-pull-context: could not update project .gitignore: %v", err)
		}
	}

	logger.Info("git-pull-context: local context ready at %s", stagePath)
	return stagePath, nil
}

// processEntry holds minimal metadata extracted from a .conv.json file.
type processEntry struct {
	Title string
	ObjID int
	Path  string // relative to workDir, forward slashes
}

// scanProcessFiles walks workDir and collects all .conv.json process entries.
// Hidden directories are skipped: a staging directory a killed pull left
// behind (.corezoid-pull-*) holds a stale copy of every process, and its name
// sorts ahead of the real files.
func scanProcessFiles(workDir string) []processEntry {
	var entries []processEntry
	filepath.WalkDir(workDir, func(path string, d os.DirEntry, err error) error { //nolint:errcheck
		if err == nil && d.IsDir() && path != workDir && strings.HasPrefix(d.Name(), ".") {
			return filepath.SkipDir
		}
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".conv.json") {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return nil
		}
		var meta struct {
			Title string `json:"title"`
			ObjID int    `json:"obj_id"`
		}
		if jsonErr := json.Unmarshal(data, &meta); jsonErr != nil {
			return nil
		}
		rel, _ := filepath.Rel(workDir, path)
		entries = append(entries, processEntry{
			Title: meta.Title,
			ObjID: meta.ObjID,
			Path:  filepath.ToSlash(rel),
		})
		return nil
	})
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	return entries
}

// docFileOrder defines the canonical order and section titles for _ext/docs/ files,
// matching the format the git mirror bot uses for Developer Notes.
var docFileOrder = []struct{ file, title string }{
	{"context.md", "Context"},
	{"invariants.md", "Invariants"},
	{"decisions.md", "Decisions"},
	{"dependencies.md", "Dependencies"},
	{"issues.md", "Issues"},
}

// Process-index modes, stored per folder as process_index in
// ~/.corezoid/config.json. The index repeats what the <id>_<title>.conv.json
// file names already say and goes stale after local edits, but CLAUDE.md is
// auto-loaded into every session: on a 1,700-process stage that is ~55k tokens
// before the first prompt. "file" keeps it available without loading it, "off"
// drops it; the default stays "inline".
const (
	processIndexInline = "inline" // default: index inside CLAUDE.md
	processIndexFile   = "file"   // index in processIndexRelPath, not auto-loaded
	processIndexOff    = "off"    // no index; Developer Notes only

	// processIndexRelPath is the index file's path relative to the project root.
	processIndexRelPath = ".corezoid/process-index.md"
)

// parseProcessIndexMode normalises a configured value. ok is false for an
// empty or unrecognised one.
func parseProcessIndexMode(v string) (mode string, ok bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case processIndexInline:
		return processIndexInline, true
	case processIndexFile:
		return processIndexFile, true
	case processIndexOff:
		return processIndexOff, true
	}
	return "", false
}

// processIndexMode reports how the per-stage process index is emitted: the
// process_index field of the current folder in ~/.corezoid/config.json, or
// "inline" when it is absent or not one of inline, file, off.
func processIndexMode() string {
	c, err := LoadConfig()
	if err != nil {
		logger.Warn("process_index: cannot read config, using %s: %v", processIndexInline, err)
		return processIndexInline
	}
	if i := matchFolder(c.Folders, resolveWorkDir()); i >= 0 {
		if raw := c.Folders[i].ProcessIndex; raw != "" {
			if m, ok := parseProcessIndexMode(raw); ok {
				return m
			}
			logger.Warn("process_index: %q is not inline, file or off, using %s", raw, processIndexInline)
		}
	}
	return processIndexInline
}

// buildProcessIndex renders the process list as a markdown section.
func buildProcessIndex(stageID int, stageName string, processes []processEntry) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("## Stage %d_%s process index\n\n", stageID, stageName))
	for _, p := range processes {
		title := p.Title
		if title == "" {
			title = fmt.Sprintf("Process %d", p.ObjID)
		}
		sb.WriteString(fmt.Sprintf("- %s  `%s`  (id %d)\n", title, p.Path, p.ObjID))
	}
	return sb.String()
}

// buildMirrorBlock generates the corezoid-mirror CLAUDE.md block.
// It assembles Developer Notes from _ext/docs/*.md (matching mirror-bot format),
// followed by the process index when mode asks for it inline (a
// one-line pointer in "file" mode, nothing in "off" mode). Everything lives
// inside the mirror markers so the real mirror bot will overwrite cleanly when
// Gitea becomes available.
func buildMirrorBlock(mode string, stageID int, stageName, extDocsDir string, processes []processEntry) string {
	var sb strings.Builder
	sb.WriteString(mirrorBeginMarker + "\n")

	// --- Developer Notes from _ext/docs/ ---
	var notesSB strings.Builder
	for _, df := range docFileOrder {
		data, err := os.ReadFile(filepath.Join(extDocsDir, df.file))
		if err != nil || strings.TrimSpace(string(data)) == "" {
			continue // skip missing or empty files — no empty section headers
		}
		notesSB.WriteString(fmt.Sprintf("### %s\n\n", df.title))
		notesSB.WriteString(strings.TrimRight(string(data), "\n") + "\n\n")
	}
	if notesSB.Len() > 0 {
		sb.WriteString("## Developer Notes\n\n")
		sb.WriteString(notesSB.String())
	}

	// --- Process index ---
	switch mode {
	case processIndexInline:
		sb.WriteString(buildProcessIndex(stageID, stageName, processes))
	case processIndexFile:
		sb.WriteString(processIndexPointer(len(processes)))
	}
	sb.WriteString(mirrorEndMarker + "\n")
	return sb.String()
}

// processIndexPointer is the CLAUDE.md line that replaces the index in "file"
// mode. n < 0 omits the process count (the mirror bot's file does not carry one).
func processIndexPointer(n int) string {
	count := ""
	if n >= 0 {
		count = fmt.Sprintf(" (%d processes)", n)
	}
	return fmt.Sprintf("Process index%s: `%s`. Read it only when needed; "+
		"`find . -name '<id>_*'` is usually enough.\n", count, processIndexRelPath)
}

// addProcessIndexPointer puts the pointer line at the end of a mirror block.
func addProcessIndexPointer(block string) string {
	end := strings.LastIndex(block, mirrorEndMarker)
	if end == -1 {
		return block
	}
	return block[:end] + processIndexPointer(-1) + block[end:]
}

// refreshProcessIndexFile rewrites (file mode) or removes (other modes)
// <root>/.corezoid/process-index.md from the .conv.json files under root. It is
// the mirror-mode counterpart of the write in generateLocalCLAUDEMD: there the
// bot owns CLAUDE.md, but the index file still has to follow each pull and push.
func refreshProcessIndexFile(mode, root string) {
	authStateMu.RLock()
	sid := stageID
	authStateMu.RUnlock()
	var processes []processEntry
	if mode == processIndexFile {
		processes = scanProcessFiles(root)
	}
	writeProcessIndexFile(mode, root, sid, detectStageName(root, sid), processes)
}

// stripProcessIndex removes the "## Stage … process index" section from a
// mirror block and reports whether it found one. The section runs from its
// heading to the next "## " heading or the end marker, so sections the bot
// writes after the index stay. The mirror bot's CLAUDE.md always carries the
// index, so copyStageCLAUDEMD drops it when the folder's process_index is off
// or file; Developer Notes and anything outside the markers are untouched.
func stripProcessIndex(block string) (string, bool) {
	start := -1
	for off := 0; off < len(block); {
		i := strings.Index(block[off:], "\n## Stage ")
		if i == -1 {
			break
		}
		line := block[off+i+1:]
		if nl := strings.IndexByte(line, '\n'); nl != -1 {
			line = line[:nl]
		}
		if strings.HasSuffix(strings.TrimSpace(line), " process index") {
			start = off + i + 1
			break
		}
		off += i + 1
	}
	if start == -1 {
		return block, false
	}
	end := strings.Index(block[start:], mirrorEndMarker)
	if end == -1 {
		return block, false
	}
	section := block[start : start+end]
	if next := strings.Index(section[1:], "\n## "); next != -1 {
		end = next + 2 // keep the "\n" that ends the last index line
	}
	return block[:start] + block[start+end:], true
}

// processIndexGitignore keeps the generated file out of the user's commits: it
// can list thousands of internal process paths and goes stale on every pull. It
// sits inside .corezoid/, so the project's own .gitignore is never touched.
const processIndexGitignore = "# generated by the Corezoid plugin; not for version control\n*\n"

// writeProcessIndexFile writes the index to <root>/.corezoid/process-index.md
// when mode is "file", together with a .gitignore that ignores it, and removes
// both again in the other modes. mode is passed in so one operation uses one
// reading of the setting.
//
// .corezoid/ is also the workspaceProvisionedMarker directory (config.go),
// which pruneAbandonedFolder needs to stay in place. So nothing here removes
// the directory, and the other modes touch only what this function wrote.
func writeProcessIndexFile(mode, root string, stageID int, stageName string, processes []processEntry) {
	path := filepath.Join(root, filepath.FromSlash(processIndexRelPath))
	dir := filepath.Dir(path)
	ignore := filepath.Join(dir, ".gitignore")
	if mode != processIndexFile {
		if err := os.Remove(path); err != nil {
			return // no index file was ever written here: leave .corezoid/ alone
		}
		// Only our own .gitignore: one the user edited stays.
		if data, err := os.ReadFile(ignore); err == nil && string(data) == processIndexGitignore {
			os.Remove(ignore) //nolint:errcheck
		}
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		logger.Warn("git-pull-context: could not create %s: %v", dir, err)
		return
	}
	if _, err := os.Stat(ignore); os.IsNotExist(err) {
		if err := os.WriteFile(ignore, []byte(processIndexGitignore), 0o644); err != nil {
			logger.Warn("git-pull-context: could not write %s: %v", ignore, err)
		}
	}
	body := "# Process index (generated, may be stale after local edits)\n\n" +
		buildProcessIndex(stageID, stageName, processes)
	if err := writeFileAtomically(path, []byte(body), 0o644); err != nil {
		logger.Warn("git-pull-context: could not write %s: %v", path, err)
	}
}

// extractMirrorBlock returns the BEGIN…END corezoid-mirror region of s,
// markers included and terminated by a single newline, and true. It returns
// "", false when s holds no complete block.
func extractMirrorBlock(s string) (string, bool) {
	start := strings.Index(s, mirrorBeginMarker)
	if start == -1 {
		return "", false
	}
	end := strings.Index(s[start:], mirrorEndMarker)
	if end == -1 {
		return "", false
	}
	return s[start:start+end+len(mirrorEndMarker)] + "\n", true
}

// injectMirrorBlock replaces the corezoid-mirror block inside existing content,
// or prepends a new block if none is present.
// Content outside the markers (e.g. Developer Notes added by the skill) is preserved.
//
// Only the marker-delimited part of newBlock is injected: a source that also
// carries content outside the markers (a stage CLAUDE.md that an older version
// wrote as the whole merged root file) would otherwise add that content again
// next to the copy already in existing, on every call. Blank lines between the
// block and what follows it are normalised, so repeated calls are idempotent.
func injectMirrorBlock(existing, newBlock string) string {
	if block, ok := extractMirrorBlock(newBlock); ok {
		newBlock = block
	}
	if start := strings.Index(existing, mirrorBeginMarker); start != -1 {
		if end := strings.Index(existing[start:], mirrorEndMarker); end != -1 {
			before := existing[:start]
			after := strings.TrimLeft(existing[start+end+len(mirrorEndMarker):], "\r\n")
			if after == "" {
				return before + newBlock
			}
			return before + newBlock + "\n" + after
		}
	}
	if strings.TrimSpace(existing) == "" {
		return newBlock
	}
	return newBlock + "\n" + existing
}

// generateLocalCLAUDEMD scans local .conv.json files and writes a CLAUDE.md
// into .git-context/<stagePath>/ and into the project root.
// Commits the result to the local repo.
func generateLocalCLAUDEMD(ctx context.Context, stagePath string) error {
	claudeMDMu.Lock()
	defer claudeMDMu.Unlock()

	sid := func() int {
		authStateMu.RLock()
		defer authStateMu.RUnlock()
		return stageID
	}()

	workDir, _ := os.Getwd()
	contextDir := gitContextDir()
	stageName := detectStageName(workDir, sid)

	extDocsDir := filepath.Join(contextDir, filepath.FromSlash(stagePath), "_ext", "docs")
	processes := scanProcessFiles(workDir)
	mode := processIndexMode()
	newBlock := buildMirrorBlock(mode, sid, stageName, extDocsDir, processes)

	stageClaudeFile := filepath.Join(contextDir, filepath.FromSlash(stagePath), "CLAUDE.md")
	rootClaude := filepath.Clean(filepath.Join(contextDir, "..", "CLAUDE.md"))

	// Merge against the actual project-root CLAUDE.md (not the stage-tracked
	// copy) — that's the file we're about to overwrite, so it's the one whose
	// outside-marker content must be preserved. injectMirrorBlock replaces
	// only the mirror block, keeping anything a developer added outside it.
	var existing string
	if data, err := os.ReadFile(rootClaude); err == nil {
		existing = string(data)
	}
	merged := injectMirrorBlock(existing, newBlock)

	// The stage copy holds only the mirror block, the shape the mirror bot
	// produces. Writing the merged root file here made copyStageCLAUDEMD put
	// the developer's own notes back into the root on the next server start,
	// adding one more copy of them per launch.
	if err := writeFileAtomically(stageClaudeFile, []byte(newBlock), 0o644); err != nil {
		return fmt.Errorf("cannot write stage CLAUDE.md: %w", err)
	}

	writeProcessIndexFile(mode, filepath.Dir(rootClaude), sid, stageName, processes)

	// Copy to project root so Claude Code picks it up as context.
	if err := writeRootCLAUDEMD(rootClaude, []byte(merged)); err != nil {
		logger.Warn("git-pull-context: could not write CLAUDE.md to project root: %v", err)
	}

	// Commit only if something changed.
	runGit(ctx, contextDir, "add", filepath.Join(filepath.FromSlash(stagePath), "CLAUDE.md")) //nolint:errcheck
	if _, noChanges := runGit(ctx, contextDir, "diff", "--cached", "--quiet"); noChanges != nil {
		runGit(ctx, contextDir, "commit", "-m", //nolint:errcheck
			fmt.Sprintf("docs: regenerate CLAUDE.md for stage %d", sid))
	}

	logger.Info("git-pull-context: local CLAUDE.md written (%d processes, docs=%s)",
		len(processes), extDocsDir)
	return nil
}

// getDefaultBranch queries the remote for its HEAD branch name (master/main/…).
func getDefaultBranch(ctx context.Context, dir string) string {
	out, err := runGit(ctx, dir, "remote", "show", "origin")
	if err != nil {
		return "master"
	}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "HEAD branch:") {
			parts := strings.SplitN(line, ":", 2)
			if len(parts) == 2 {
				return strings.TrimSpace(parts[1])
			}
		}
	}
	return "master"
}

// reconnectToGitea transitions .git-context/ from local-only mode to a real
// Gitea remote:
//  1. Add remote + fetch (validates connectivity)
//  2. Back up the full offline history (branch) and snapshot _ext/ on disk —
//     `git stash` alone is not enough here because gitPushContext commits
//     _ext/ edits straight to HEAD in local mode, so by the time we reconnect
//     there is usually nothing left uncommitted for stash to catch.
//  3. Reset hard to remote state
//  4. Merge the on-disk _ext/ snapshot into the freshly-reset tree (not stash
//     pop, and not a blind overwrite either — see mergeExtSnapshot): files
//     that only existed locally are restored, files identical on both sides
//     are left alone, and files that genuinely conflict keep the remote
//     version in place while the local version is saved alongside instead of
//     being silently discarded.
//  5. Push merged _ext/ to remote
//
// The backup branch is kept (not deleted) so a user can recover anything the
// _ext/-only snapshot didn't cover (e.g. they'd committed outside _ext/ by hand).
// Returns a human-readable summary (reconnect result + any conflicts found) so
// callers can surface it all the way to the MCP tool response, not just the
// server log.
func reconnectToGitea(ctx context.Context, repoURL, gLogin, gSecret string) (string, error) {
	targetDir := gitContextDir()

	// Add remote (plain URL — no credentials embedded, see runGitAuthed).
	if out, err := runGit(ctx, targetDir, "remote", "add", "origin", repoURL); err != nil {
		return "", fmt.Errorf("remote add failed: %s", out)
	}

	// Fetch — proves Gitea is reachable.
	if out, err := runGitAuthed(ctx, targetDir, gLogin, gSecret, "fetch", "origin"); err != nil {
		runGit(ctx, targetDir, "remote", "remove", "origin") //nolint:errcheck (rollback)
		return "", fmt.Errorf("fetch failed: %s", out)
	}

	branch := getDefaultBranch(ctx, targetDir)

	// Preserve the entire offline history under a recovery branch before
	// discarding it from the working branch — reset --hard below would
	// otherwise drop every commit made while offline, not just uncommitted
	// edits.
	backupBranch := fmt.Sprintf("corezoid-local-backup-%s", strings.TrimSpace(headShortSHA(ctx, targetDir)))
	if out, err := runGit(ctx, targetDir, "branch", backupBranch, "HEAD"); err != nil {
		logger.Warn("git-pull-context: could not create backup branch %s before reconnect: %s", backupBranch, out)
	}

	// Snapshot the current _ext/ tree from disk. This captures both committed
	// and uncommitted offline edits, unlike `git stash` which only sees
	// uncommitted changes.
	extDir := filepath.Join(targetDir, "_ext")
	snapshotDir, snapErr := os.MkdirTemp("", "corezoid-ext-snapshot-*")
	hasSnapshot := false
	if snapErr != nil {
		logger.Warn("git-pull-context: could not create temp dir for _ext/ snapshot: %v", snapErr)
	} else {
		defer os.RemoveAll(snapshotDir)
		if _, statErr := os.Stat(extDir); statErr == nil {
			if err := copyDirRecursive(extDir, snapshotDir); err != nil {
				logger.Warn("git-pull-context: could not snapshot _ext/ before reconnect: %v", err)
			} else {
				hasSnapshot = true
			}
		}
	}

	// Reset to remote — take authoritative mirror state.
	if out, err := runGit(ctx, targetDir, "reset", "--hard", "origin/"+branch); err != nil {
		return "", fmt.Errorf("reset to remote failed: %s", out)
	}

	// Merge the offline _ext/ snapshot into the freshly-reset (remote) tree.
	var conflicts []string
	if hasSnapshot {
		var mergeErr error
		conflicts, mergeErr = mergeExtSnapshot(snapshotDir, extDir)
		if mergeErr != nil {
			logger.Warn("git-pull-context: could not merge _ext/ snapshot after reconnect (offline history is still available on branch %s): %v", backupBranch, mergeErr)
		}
	}

	// Push merged _ext/ if anything changed.
	runGit(ctx, targetDir, "add", "_ext/") //nolint:errcheck
	if _, noChanges := runGit(ctx, targetDir, "diff", "--cached", "--quiet"); noChanges != nil {
		runGit(ctx, targetDir, "commit", "-m", "docs: merge local offline context on reconnect") //nolint:errcheck
	}
	if gitHasUnpushedCommits(ctx, targetDir) {
		if out, err := runGitAuthed(ctx, targetDir, gLogin, gSecret, "push", "origin", branch); err != nil {
			logger.Warn("git-pull-context: reconnect push failed: %s", out)
		}
	}

	msg := fmt.Sprintf("reconnected to Gitea (branch=%s, offline history backed up to %s)", branch, backupBranch)
	if len(conflicts) > 0 {
		msg += fmt.Sprintf("\n%d file(s) in _ext/ changed on the remote while offline and conflict with your local edits — remote version kept, local version saved alongside as '<file>.local-conflict' (full offline history is on branch %s):\n  - %s",
			len(conflicts), backupBranch, strings.Join(conflicts, "\n  - "))
	}
	logger.Info("git-pull-context: %s", msg)
	return msg, nil
}

// mergeExtSnapshot restores snapshotDir (the pre-reconnect local _ext/ state)
// into extDir (the just-reset, remote _ext/ state), file by file:
//   - a file that only exists locally is restored as-is (pure local addition)
//   - a file that exists in both and is byte-identical is left alone
//   - a file that exists in both and differs is a genuine conflict: the remote
//     version stays in place (consistent with "remote wins" everywhere else in
//     the mirror), the local version is written alongside as
//     "<file>.local-conflict" instead of being silently discarded, and its
//     path is returned so the caller can surface it instead of only logging it.
func mergeExtSnapshot(snapshotDir, extDir string) ([]string, error) {
	var conflicts []string
	err := filepath.WalkDir(snapshotDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, relErr := filepath.Rel(snapshotDir, path)
		if relErr != nil {
			return relErr
		}
		localData, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		remotePath := filepath.Join(extDir, rel)
		remoteData, remoteErr := os.ReadFile(remotePath)
		switch {
		case os.IsNotExist(remoteErr):
			if err := os.MkdirAll(filepath.Dir(remotePath), 0755); err != nil {
				return err
			}
			return os.WriteFile(remotePath, localData, 0644)
		case remoteErr != nil:
			return remoteErr
		case bytes.Equal(localData, remoteData):
			return nil
		default:
			conflicts = append(conflicts, filepath.ToSlash(rel))
			return os.WriteFile(remotePath+".local-conflict", localData, 0644)
		}
	})
	return conflicts, err
}

// headShortSHA returns the short SHA of HEAD, used to make backup branch
// names unique across repeated reconnect attempts. Falls back to "unknown".
func headShortSHA(ctx context.Context, dir string) string {
	out, err := runGit(ctx, dir, "rev-parse", "--short", "HEAD")
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(out)
}

// copyDirRecursive copies the contents of src into dst, creating dst if
// needed. Used to snapshot/restore _ext/ around a `git reset --hard` where
// git's own stash/checkout machinery isn't reliable for already-committed
// content (see reconnectToGitea).
func copyDirRecursive(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, relErr := filepath.Rel(src, path)
		if relErr != nil {
			return relErr
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0755)
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			return err
		}
		return os.WriteFile(target, data, 0644)
	})
}
