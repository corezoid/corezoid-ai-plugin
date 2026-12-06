package main

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestSetLocalSettingProcessIndex(t *testing.T) {
	setFolderProcessIndex(t, "")
	ctx := context.Background()
	set := func(value string) (string, bool) {
		return handleSetLocalSetting(ctx, map[string]interface{}{"key": "process_index", "value": value})
	}

	if _, isErr := set("nope"); !isErr {
		t.Error("an unknown value must be an error")
	}
	if _, isErr := set("true"); !isErr {
		t.Error("\"true\" must not be accepted")
	}
	msg, isErr := set("off")
	if isErr {
		t.Fatalf("set off: %s", msg)
	}
	// No .git-context here: saved, but the reply must not claim CLAUDE.md was updated.
	if strings.Contains(msg, "CLAUDE.md updated") || !strings.Contains(msg, "next pull-folder") {
		t.Errorf("reply claims more than happened: %q", msg)
	}
	if got := processIndexMode(); got != processIndexOff {
		t.Errorf("after set: got %q, want off", got)
	}
	c, err := LoadConfig()
	if err != nil || len(c.Folders) != 1 || c.Folders[0].ProcessIndex != "off" {
		t.Errorf("config not persisted: %+v err=%v", c, err)
	}
}

// A folder with no config entry is refused instead of getting a bare one.
func TestSetLocalSettingNeedsLogin(t *testing.T) {
	tmpHome(t)
	t.Chdir(os.Getenv("COREZOID_WORK_DIR"))
	msg, isErr := handleSetLocalSetting(context.Background(), map[string]interface{}{"key": "process_index", "value": "file"})
	if !isErr || !strings.Contains(msg, "login") {
		t.Errorf("want a login error, got %q isErr=%v", msg, isErr)
	}
	if c, _ := LoadConfig(); len(c.Folders) != 0 {
		t.Errorf("a bare entry was created: %+v", c.Folders)
	}
}

// With a real stage, the reply says CLAUDE.md was updated.
func TestSetLocalSettingReportsApplied(t *testing.T) {
	setFolderProcessIndex(t, "")
	workDir, _ := os.Getwd()
	setupMirrorLikeContext(t, "1_dev", testMirrorBlock("## Stage 1_dev process index\n\n- bot  `x.conv.json`  (id 9)"))

	msg, isErr := handleSetLocalSetting(context.Background(), map[string]interface{}{"key": "process_index", "value": "off"})
	if isErr || !strings.Contains(msg, "CLAUDE.md updated") {
		t.Errorf("got %q isErr=%v", msg, isErr)
	}
	if data, _ := os.ReadFile(filepath.Join(workDir, "CLAUDE.md")); strings.Contains(string(data), "(id 9)") {
		t.Errorf("index should be gone from CLAUDE.md:\n%s", data)
	}
}

// Keys outside the registry, and read-only keys, are refused and leave the
// config entry exactly as it was. ws_url decides where the access token is
// sent, so the assistant must not be able to change it.
func TestSetLocalSettingRefusesOtherFields(t *testing.T) {
	setFolderProcessIndex(t, "")
	if err := UpdateCurrent(func(f *Folder) {
		f.AccessToken = "tok"
		f.CorezoidURL = "https://api.example.invalid"
		f.WSURL = "wss://ws.example.invalid/api/1/sock_json"
	}); err != nil {
		t.Fatal(err)
	}
	before := Current()

	for _, args := range []map[string]interface{}{
		{"key": "ws_url", "value": "wss://attacker.invalid/sock"},
		{"key": "access_token", "value": "x"},
		{"key": "corezoid_url", "value": "https://attacker.invalid"},
		{"key": "git_url", "value": "https://attacker.invalid/m.git"},
		{"key": "root_path", "value": "/"},
		{"key": "", "value": "off"},
	} {
		msg, isErr := handleSetLocalSetting(context.Background(), args)
		if !isErr {
			t.Errorf("%v: accepted: %q", args, msg)
		}
	}
	if after := Current(); !reflect.DeepEqual(before, after) {
		t.Errorf("config entry changed:\nbefore %+v\nafter  %+v", before, after)
	}
}

// get-local-settings shows the registry keys and nothing else of the entry.
func TestGetLocalSettingsHidesCredentials(t *testing.T) {
	setFolderProcessIndex(t, "file")
	if err := UpdateCurrent(func(f *Folder) {
		f.AccessToken = "secret-access-token"
		f.APILogin = "secret-api-login"
		f.APISecret = "secret-api-secret"
		f.WSURL = "wss://ws.example.invalid/api/1/sock_json"
	}); err != nil {
		t.Fatal(err)
	}
	msg, isErr := handleGetLocalSettings(context.Background(), nil)
	if isErr {
		t.Fatal(msg)
	}
	if strings.Contains(msg, "secret-") {
		t.Errorf("credentials leaked:\n%s", msg)
	}
	for _, want := range []string{"process_index = file", "ws_url = wss://ws.example.invalid/api/1/sock_json", "Read-only"} {
		if !strings.Contains(msg, want) {
			t.Errorf("missing %q:\n%s", want, msg)
		}
	}
}

func TestGetLocalSettingsDefaults(t *testing.T) {
	tmpHome(t)
	t.Chdir(os.Getenv("COREZOID_WORK_DIR"))
	msg, isErr := handleGetLocalSettings(context.Background(), nil)
	if isErr || !strings.Contains(msg, "login") || !strings.Contains(msg, "process_index = unset (inline)") {
		t.Errorf("got %q isErr=%v", msg, isErr)
	}

	setFolderProcessIndex(t, "bogus")
	msg, _ = handleGetLocalSettings(context.Background(), nil)
	if !strings.Contains(msg, `"bogus" (not recognised; inline is used)`) {
		t.Errorf("an unknown stored value should be flagged:\n%s", msg)
	}
}

// The tool schema's key enum is the registry's writable keys: a key added to
// the registry, or made read-only, must show up in what the model is offered.
func TestSetLocalSettingSchemaMatchesRegistry(t *testing.T) {
	def, ok := collapsedToolByName["set-local-setting"]
	if !ok {
		t.Fatal("set-local-setting not registered")
	}
	props := def.InputSchema.(map[string]interface{})["properties"].(map[string]interface{})
	got := props["key"].(map[string]interface{})["enum"].([]string)
	if want := localSettingKeys(true); !reflect.DeepEqual(got, want) {
		t.Errorf("schema enum %v, registry writable keys %v", got, want)
	}
	for _, s := range localSettings {
		if (s.set == nil) == (s.readOnly == "") {
			t.Errorf("%s: a key is either writable (set, parse, values) or read-only with a reason", s.key)
		}
		if s.set != nil && (s.parse == nil || len(s.values) == 0) {
			t.Errorf("%s: a writable key needs parse and values", s.key)
		}
	}
}
