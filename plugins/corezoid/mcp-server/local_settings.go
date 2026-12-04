package main

import (
	"context"
	"fmt"
	"os"
	"strings"
)

// Local settings are per-folder plugin preferences kept on the folder's entry
// in ~/.corezoid/config.json. get-local-settings and set-local-setting reach
// them so the assistant never opens that file: it also holds the access token
// and api_secret.
//
// Only keys listed in localSettings are reachable, and the other fields of the
// entry are never read back or written. Adding a key is a security decision. A
// key the assistant may write must not decide where credentials or requests go:
// an instruction injected into task data or an API response could otherwise
// redirect them. Such a key is listed without set, so it can be read but only
// the user changes it.
type localSetting struct {
	key         string
	description string
	// def is what an unset value means, shown in place of an empty one.
	def string
	get func(*Folder) string
	// parse validates and normalises a value for set and reports whether it is
	// allowed; values lists the allowed ones for messages and the tool schema.
	parse  func(string) (string, bool)
	values []string
	// set is nil for a read-only key; readOnly then says why and how the user
	// changes it.
	set      func(*Folder, string)
	readOnly string
	// apply, when set, runs after a successful save and returns a sentence for
	// the reply.
	apply func(context.Context) string
}

var localSettings = []localSetting{
	{
		key: "process_index",
		description: "how pull-folder / push-process list the stage's processes in the auto-loaded CLAUDE.md: " +
			"inline (full index), file (.corezoid/process-index.md, git-ignored; CLAUDE.md keeps a pointer), off (no index)",
		def:    processIndexInline,
		get:    func(f *Folder) string { return f.ProcessIndex },
		parse:  parseProcessIndexMode,
		values: []string{processIndexInline, processIndexFile, processIndexOff},
		set:    func(f *Folder, v string) { f.ProcessIndex = v },
		apply: func(ctx context.Context) string {
			if regenerateLocalCLAUDEMDIfNeeded(ctx) {
				return "CLAUDE.md updated."
			}
			return "CLAUDE.md was not regenerated (no git context or stage path yet); it applies on the next pull-folder."
		},
	},
	{
		key:         "ws_url",
		description: "Git Call build / deploy WebSocket address, for self-hosted installs whose socket is not where the API URL suggests",
		def:         "derived from the API URL",
		get:         func(f *Folder) string { return f.WSURL },
		readOnly: "the build WebSocket is sent the access token, so only the user sets it: " +
			"in this folder's entry of ~/.corezoid/config.json or with the " + envWSURL + " environment variable",
	},
}

func findLocalSetting(key string) (localSetting, bool) {
	for _, s := range localSettings {
		if s.key == key {
			return s, true
		}
	}
	return localSetting{}, false
}

func localSettingKeys(writableOnly bool) []string {
	var keys []string
	for _, s := range localSettings {
		if !writableOnly || s.set != nil {
			keys = append(keys, s.key)
		}
	}
	return keys
}

// display renders s's value on f (nil f: no config entry) for get-local-settings.
func (s localSetting) display(f *Folder) string {
	raw := ""
	if f != nil {
		raw = s.get(f)
	}
	switch {
	case strings.TrimSpace(raw) == "":
		return "unset (" + s.def + ")"
	case s.parse != nil:
		if _, ok := s.parse(raw); !ok {
			return fmt.Sprintf("%q (not recognised; %s is used)", raw, s.def)
		}
	}
	return raw
}

// handleGetLocalSettings is the MCP tool handler for "get-local-settings".
func handleGetLocalSettings(_ context.Context, _ map[string]interface{}) (string, bool) {
	f := Current()
	var sb strings.Builder
	if f == nil {
		sb.WriteString("This folder has no entry in ~/.corezoid/config.json yet (run 'login'); defaults apply.\n")
	} else {
		sb.WriteString("Local settings of this folder:\n")
	}
	for _, s := range localSettings {
		access := "Read-only here: " + s.readOnly
		if s.set != nil {
			access = "Writable with set-local-setting: " + strings.Join(s.values, " | ")
		}
		fmt.Fprintf(&sb, "- %s = %s — %s. %s.\n", s.key, s.display(f), s.description, access)
	}
	if v := strings.TrimSpace(os.Getenv(envWSURL)); v != "" {
		fmt.Fprintf(&sb, "%s is set and overrides ws_url.\n", envWSURL)
	}
	return sb.String(), false
}

// handleSetLocalSetting is the MCP tool handler for "set-local-setting". It
// saves one key through UpdateCurrent (config lock, atomic write) and applies
// it right away when the key says how.
func handleSetLocalSetting(ctx context.Context, args map[string]interface{}) (string, bool) {
	key := strings.TrimSpace(optStrArg(args, "key"))
	s, ok := findLocalSetting(key)
	if !ok {
		return fmt.Sprintf("Error: %q is not a local setting. Writable: %s. No other field of the config entry "+
			"(credentials, URLs, ids) can be read or changed through this tool.",
			key, strings.Join(localSettingKeys(true), ", ")), true
	}
	if s.set == nil {
		return fmt.Sprintf("Error: %s is read-only here: %s.", s.key, s.readOnly), true
	}
	raw := optStrArg(args, "value")
	value, ok := s.parse(raw)
	if !ok {
		return fmt.Sprintf("Error: %s must be one of %s, got %q.", s.key, strings.Join(s.values, ", "), raw), true
	}
	if Current() == nil {
		// UpdateCurrent would create a bare entry; a folder that never logged in
		// has nothing to configure yet.
		return "Error: this folder has no entry in ~/.corezoid/config.json. Run the 'login' tool first.", true
	}
	if err := UpdateCurrent(func(f *Folder) { s.set(f, value) }); err != nil {
		return fmt.Sprintf("Error: cannot save to ~/.corezoid/config.json: %v", err), true
	}
	msg := fmt.Sprintf("%s = %s saved for this folder.", s.key, value)
	if s.apply != nil {
		msg += " " + s.apply(ctx)
	}
	return msg, false
}
