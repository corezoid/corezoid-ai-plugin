package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testMirrorBlock(body string) string {
	return mirrorBeginMarker + "\n" + body + "\n" + mirrorEndMarker + "\n"
}

func TestInjectMirrorBlock(t *testing.T) {
	block := testMirrorBlock("## Stage 1_dev process index\n\n- a  `a.conv.json`  (id 1)")
	notes := "# CLAUDE.md\n\nDeveloper notes.\n"

	tests := []struct {
		name     string
		existing string
		newBlock string
		want     string
	}{
		{"empty root", "", block, block},
		{"root without block", notes, block, block + "\n" + notes},
		{
			"replaces old block, keeps notes",
			testMirrorBlock("old") + "\n" + notes,
			block,
			block + "\n" + notes,
		},
		{
			"keeps content before the block",
			"intro\n" + testMirrorBlock("old") + "\n" + notes,
			block,
			"intro\n" + block + "\n" + notes,
		},
		{
			"injects only the marker region of a source carrying notes",
			testMirrorBlock("old") + "\n" + notes,
			block + "\n" + notes,
			block + "\n" + notes,
		},
		{
			"collapses the blank lines left behind the block",
			testMirrorBlock("old") + "\n\n\n\n" + notes,
			block,
			block + "\n" + notes,
		},
		{"block only, nothing after", testMirrorBlock("old"), block, block},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := injectMirrorBlock(tt.existing, tt.newBlock); got != tt.want {
				t.Errorf("injectMirrorBlock() =\n%q\nwant\n%q", got, tt.want)
			}
		})
	}
}

func TestInjectMirrorBlockIsIdempotent(t *testing.T) {
	block := testMirrorBlock("index")
	notes := "# CLAUDE.md\n\nDeveloper notes.\n"
	first := injectMirrorBlock(notes, block)
	got := first
	for i := 0; i < 5; i++ {
		got = injectMirrorBlock(got, block)
	}
	if got != first {
		t.Errorf("repeated injects changed the file:\nfirst %q\nlast  %q", first, got)
	}
}

// TestCopyStageCLAUDEMDDoesNotDuplicateNotes reproduces the launch-by-launch
// growth of the project-root CLAUDE.md: a stage copy that holds the merged
// root file (as generateLocalCLAUDEMD used to write it) must not add the
// developer's notes to the root again on each server start.
func TestCopyStageCLAUDEMDDoesNotDuplicateNotes(t *testing.T) {
	workDir := t.TempDir()
	t.Chdir(workDir)

	const stagePath = "1_dev"
	stageDir := filepath.Join(gitContextDir(), stagePath)
	if err := os.MkdirAll(stageDir, 0o755); err != nil {
		t.Fatal(err)
	}

	notes := "# CLAUDE.md\n\nDeveloper notes.\n"
	root := testMirrorBlock("index") + "\n" + notes
	rootFile := filepath.Join(workDir, "CLAUDE.md")
	if err := os.WriteFile(rootFile, []byte(root), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stageDir, "CLAUDE.md"), []byte(root), 0o644); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 3; i++ {
		copyStageCLAUDEMD(gitContextDir(), stagePath)
	}

	data, err := os.ReadFile(rootFile)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	if n := strings.Count(got, "Developer notes."); n != 1 {
		t.Errorf("developer notes appear %d times, want 1:\n%s", n, got)
	}
	if got != root {
		t.Errorf("root CLAUDE.md changed:\n%q\nwant\n%q", got, root)
	}
}

// setFolderProcessIndex isolates HOME, chdirs into a fresh folder and stores
// mode (when non-empty) as that folder's process_index.
func setFolderProcessIndex(t *testing.T, mode string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Chdir(t.TempDir())
	if mode == "" {
		return
	}
	if err := UpdateCurrent(func(f *Folder) { f.ProcessIndex = mode }); err != nil {
		t.Fatal(err)
	}
}

func TestProcessIndexModes(t *testing.T) {
	procs := []processEntry{{Title: "Support", Path: "a/1_Support.conv.json", ObjID: 1}}
	tests := []struct {
		cfg         string
		wantIndex   bool
		wantPointer bool
	}{
		{"", true, false},
		{"inline", true, false},
		{"bogus", true, false},
		{"off", false, false},
		{"file", false, true},
	}
	for _, tt := range tests {
		t.Run("mode="+tt.cfg, func(t *testing.T) {
			setFolderProcessIndex(t, tt.cfg)
			got := buildMirrorBlock(processIndexMode(), 83, "dev", t.TempDir(), procs)
			if has := strings.Contains(got, "process index\n"); has != tt.wantIndex {
				t.Errorf("index present = %v, want %v:\n%s", has, tt.wantIndex, got)
			}
			if has := strings.Contains(got, processIndexRelPath); has != tt.wantPointer {
				t.Errorf("pointer present = %v, want %v:\n%s", has, tt.wantPointer, got)
			}
			if !strings.HasPrefix(got, mirrorBeginMarker) || !strings.HasSuffix(got, mirrorEndMarker+"\n") {
				t.Errorf("block lost its markers:\n%s", got)
			}
		})
	}
}

// The setting belongs to the folder it was written for, not to its neighbours.
func TestProcessIndexModeIsPerFolder(t *testing.T) {
	setFolderProcessIndex(t, "off")
	if got := processIndexMode(); got != processIndexOff {
		t.Fatalf("configured folder: got %q, want off", got)
	}
	t.Chdir(t.TempDir())
	if got := processIndexMode(); got != processIndexInline {
		t.Errorf("unrelated folder: got %q, want inline", got)
	}
}

func TestStripProcessIndex(t *testing.T) {
	notes := "## Developer Notes\n\n### Context\n\nkeep me\n\n"
	index := "## Stage 83_dev process index\n\n- a  `a.conv.json`  (id 1)\n"
	tests := []struct{ name, in, want string }{
		{"notes and index", mirrorBeginMarker + "\n" + notes + index + mirrorEndMarker + "\n",
			mirrorBeginMarker + "\n" + notes + mirrorEndMarker + "\n"},
		{"index only", mirrorBeginMarker + "\n" + index + mirrorEndMarker + "\n",
			mirrorBeginMarker + "\n" + mirrorEndMarker + "\n"},
		{"no index", mirrorBeginMarker + "\n" + notes + mirrorEndMarker + "\n",
			mirrorBeginMarker + "\n" + notes + mirrorEndMarker + "\n"},
		{"content after end marker kept", mirrorBeginMarker + "\n" + index + mirrorEndMarker + "\ntail\n",
			mirrorBeginMarker + "\n" + mirrorEndMarker + "\ntail\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := stripProcessIndex(tt.in); got != tt.want {
				t.Errorf("got\n%q\nwant\n%q", got, tt.want)
			}
		})
	}
}

// TestCopyStageCLAUDEMDDropsIndex: the mirror bot's index reaches the root
// CLAUDE.md by default and with "inline", and must not with "off" or "file".
func TestCopyStageCLAUDEMDDropsIndex(t *testing.T) {
	for _, mode := range []string{"", "inline", "off", "file"} {
		t.Run("mode="+mode, func(t *testing.T) {
			setFolderProcessIndex(t, mode)
			workDir, _ := os.Getwd()
			const stagePath = "1_dev"
			stageDir := filepath.Join(gitContextDir(), stagePath)
			if err := os.MkdirAll(stageDir, 0o755); err != nil {
				t.Fatal(err)
			}
			src := testMirrorBlock("## Developer Notes\n\nnotes\n\n## Stage 1_dev process index\n\n- a  `a.conv.json`  (id 1)")
			if err := os.WriteFile(filepath.Join(stageDir, "CLAUDE.md"), []byte(src), 0o644); err != nil {
				t.Fatal(err)
			}
			copyStageCLAUDEMD(gitContextDir(), stagePath)
			data, err := os.ReadFile(filepath.Join(workDir, "CLAUDE.md"))
			if err != nil {
				t.Fatal(err)
			}
			got := string(data)
			if !strings.Contains(got, "notes") {
				t.Errorf("developer notes lost:\n%s", got)
			}
			if has := strings.Contains(got, "process index"); has != (mode == "" || mode == "inline") {
				t.Errorf("index present = %v for mode %q:\n%s", has, mode, got)
			}
		})
	}
}

// Mirror mode with "file": the bot's index is replaced by a pointer, the index
// file is written from the local .conv.json files, and it follows later pulls
// and a switch to another mode.
func TestMirrorModeProcessIndexFile(t *testing.T) {
	setFolderProcessIndex(t, "file")
	workDir, _ := os.Getwd()

	const stagePath = "1_dev"
	stageDir := filepath.Join(gitContextDir(), stagePath)
	if err := os.MkdirAll(stageDir, 0o755); err != nil {
		t.Fatal(err)
	}
	src := testMirrorBlock("## Developer Notes\n\nnotes\n\n## Stage 1_dev process index\n\n- bot  `x.conv.json`  (id 9)")
	if err := os.WriteFile(filepath.Join(stageDir, "CLAUDE.md"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workDir, "f"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "f", "7_Support.conv.json"),
		[]byte(`{"title":"Support","obj_id":7}`), 0o644); err != nil {
		t.Fatal(err)
	}

	copyStageCLAUDEMD(gitContextDir(), stagePath)

	root, err := os.ReadFile(filepath.Join(workDir, "CLAUDE.md"))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(root); !strings.Contains(got, "notes") || !strings.Contains(got, processIndexRelPath) ||
		strings.Contains(got, "(id 9)") {
		t.Errorf("root CLAUDE.md should keep notes, point at the index file and drop the bot's index:\n%s", got)
	}
	idxPath := filepath.Join(workDir, filepath.FromSlash(processIndexRelPath))
	idx, err := os.ReadFile(idxPath)
	if err != nil {
		t.Fatalf("index file not written: %v", err)
	}
	ignorePath := filepath.Join(filepath.Dir(idxPath), ".gitignore")
	if ig, err := os.ReadFile(ignorePath); err != nil || !strings.Contains(string(ig), "*") {
		t.Errorf("index folder must ignore itself so the file is not committed: %v %q", err, ig)
	}
	if got := string(idx); !strings.Contains(got, "Support") || !strings.Contains(got, "f/7_Support.conv.json") {
		t.Errorf("index file lacks the local process:\n%s", got)
	}

	// A later pull-folder / push-process adds a process; the file follows.
	if err := os.WriteFile(filepath.Join(workDir, "f", "8_Billing.conv.json"),
		[]byte(`{"title":"Billing","obj_id":8}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// Make .git-context/ a clone-like repo with a remote: the online branch.
	ctx := context.Background()
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", "https://example.invalid/m.git"}} {
		if _, err := runGit(ctx, gitContextDir(), args...); err != nil {
			t.Skipf("git unavailable: %v", err)
		}
	}
	regenerateLocalCLAUDEMDIfNeeded(ctx)
	idx, _ = os.ReadFile(idxPath)
	if !strings.Contains(string(idx), "Billing") {
		t.Errorf("index file not refreshed:\n%s", idx)
	}

	// Leaving "file" mode removes the leftover.
	if err := UpdateCurrent(func(f *Folder) { f.ProcessIndex = "off" }); err != nil {
		t.Fatal(err)
	}
	copyStageCLAUDEMD(gitContextDir(), stagePath)
	if _, err := os.Stat(idxPath); !os.IsNotExist(err) {
		t.Errorf("index file should be removed in off mode, stat err = %v", err)
	}
	if _, err := os.Stat(filepath.Dir(idxPath)); err != nil {
		t.Errorf(".corezoid/ is the provisioned-workspace marker and must stay: %v", err)
	}
}

// A .gitignore the user changed, or other files in .corezoid/, survive leaving "file" mode.
func TestLeavingFileModeKeepsUserContent(t *testing.T) {
	root := t.TempDir()
	writeProcessIndexFile(processIndexFile, root, 1, "dev", nil)
	dir := filepath.Join(root, ".corezoid")
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "other.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeProcessIndexFile(processIndexOff, root, 1, "dev", nil)
	for _, name := range []string{".gitignore", "other.txt"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("%s should survive: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "process-index.md")); !os.IsNotExist(err) {
		t.Errorf("index file should be gone, stat err = %v", err)
	}
}

// In inline / off mode with no index file ever written, .corezoid/ (the
// provisioned-workspace marker, possibly empty) is left exactly as it was.
func TestNonFileModesLeaveMarkerDirAlone(t *testing.T) {
	for _, mode := range []string{processIndexInline, processIndexOff} {
		root := t.TempDir()
		marker := filepath.Join(root, workspaceProvisionedMarker)
		if err := os.Mkdir(marker, 0o700); err != nil {
			t.Fatal(err)
		}
		writeProcessIndexFile(mode, root, 1, "dev", nil)
		if _, err := os.Stat(marker); err != nil {
			t.Errorf("mode %s removed the marker directory: %v", mode, err)
		}
	}
}

// push-process in mirror mode re-applies a changed setting to CLAUDE.md
// without waiting for the next pull-folder.
func TestMirrorModePushReappliesSetting(t *testing.T) {
	setFolderProcessIndex(t, "")
	workDir, _ := os.Getwd()
	ctx := context.Background()
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", "https://example.invalid/m.git"}} {
		if _, err := runGit(ctx, gitContextDir(), args...); err != nil {
			t.Skipf("git unavailable: %v", err)
		}
	}
	const stagePath = "1_dev"
	stageDir := filepath.Join(gitContextDir(), stagePath)
	if err := os.MkdirAll(stageDir, 0o755); err != nil {
		t.Fatal(err)
	}
	src := testMirrorBlock("## Developer Notes\n\nnotes\n\n## Stage 1_dev process index\n\n- bot  `x.conv.json`  (id 9)")
	if err := os.WriteFile(filepath.Join(stageDir, "CLAUDE.md"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	authStateMu.Lock()
	prev := gitStagePath
	gitStagePath = stagePath
	authStateMu.Unlock()
	t.Cleanup(func() { authStateMu.Lock(); gitStagePath = prev; authStateMu.Unlock() })

	regenerateLocalCLAUDEMDIfNeeded(ctx)
	root := filepath.Join(workDir, "CLAUDE.md")
	data, _ := os.ReadFile(root)
	if !strings.Contains(string(data), "(id 9)") {
		t.Fatalf("inline: bot index should be in CLAUDE.md:\n%s", data)
	}

	if err := UpdateCurrent(func(f *Folder) { f.ProcessIndex = "off" }); err != nil {
		t.Fatal(err)
	}
	regenerateLocalCLAUDEMDIfNeeded(ctx) // a push, not a pull
	data, _ = os.ReadFile(root)
	if strings.Contains(string(data), "(id 9)") || !strings.Contains(string(data), "notes") {
		t.Errorf("off: push should have dropped the index and kept the notes:\n%s", data)
	}

	if err := UpdateCurrent(func(f *Folder) { f.ProcessIndex = "inline" }); err != nil {
		t.Fatal(err)
	}
	regenerateLocalCLAUDEMDIfNeeded(ctx)
	data, _ = os.ReadFile(root)
	if !strings.Contains(string(data), "(id 9)") {
		t.Errorf("back to inline: push should restore the index:\n%s", data)
	}
}

func TestHandleSetProcessIndex(t *testing.T) {
	setFolderProcessIndex(t, "")
	ctx := context.Background()

	if msg, isErr := handleSetProcessIndex(ctx, map[string]interface{}{}); isErr || !strings.Contains(msg, "inline") {
		t.Errorf("read default: %q isErr=%v", msg, isErr)
	}
	if _, isErr := handleSetProcessIndex(ctx, map[string]interface{}{"mode": "nope"}); !isErr {
		t.Error("an unknown mode must be an error")
	}
	if _, isErr := handleSetProcessIndex(ctx, map[string]interface{}{"mode": "off"}); isErr {
		t.Fatal("set off failed")
	}
	if got := processIndexMode(); got != processIndexOff {
		t.Errorf("after set: got %q, want off", got)
	}
	c, err := LoadConfig()
	if err != nil || len(c.Folders) != 1 || c.Folders[0].ProcessIndex != "off" {
		t.Errorf("config not persisted: %+v err=%v", c, err)
	}
	// Setting must not drop or expose the other fields of the entry.
	if msg, _ := handleSetProcessIndex(ctx, map[string]interface{}{"mode": "file"}); strings.Contains(msg, "access_token") {
		t.Errorf("reply must not mention credentials: %q", msg)
	}
}
