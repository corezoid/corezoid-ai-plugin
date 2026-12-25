package main

import (
	"fmt"
	"strings"
	"testing"
)

// The corezoid-gitcall skill documents more runtimes than js, python and
// golang, the only three the schema used to allow: lint blocked every other
// git_call before push-process could build it.
func TestGitCallSchema_AcceptsSupportedLangs(t *testing.T) {
	langs := []string{"js", "golang", "python", "php", "java", "clojure", "prolog", "lisp", "rattle", "dockerfile"}
	for _, typ := range []string{"git_call", "api_git"} {
		for _, lang := range langs {
			if err := ValidateJSONSchemaData(gitCallProcess(typ, lang), false); err != nil {
				t.Errorf("%s with lang %q must validate, got: %v", typ, lang, err)
			}
		}
		err := ValidateJSONSchemaData(gitCallProcess(typ, "cobol"), false)
		if err == nil || !strings.Contains(err.Error(), "lang") {
			t.Errorf("%s with an unknown lang must fail on lang, got: %v", typ, err)
		}
	}
}

func gitCallProcess(typ, lang string) []byte {
	return []byte(fmt.Sprintf(`{
	  "obj_type": 1, "obj_id": 1, "parent_id": 2, "title": "T", "description": "",
	  "status": "active", "params": [], "ref_mask": true, "conv_type": "process",
	  "scheme": {"nodes": [
	    {"id": "aaaaaaaaaaaaaaaaaaaaaaa1", "obj_type": 1, "title": "Start",
	     "description": "", "x": 0, "y": 0, "extra": "{}", "options": null,
	     "condition": {"logics": [{"type": "go", "to_node_id": "aaaaaaaaaaaaaaaaaaaaaaa2"}], "semaphors": []}},
	    {"id": "aaaaaaaaaaaaaaaaaaaaaaa2", "obj_type": 0, "title": "Git Call",
	     "description": "", "x": 0, "y": 0, "extra": "{}", "options": null,
	     "condition": {"logics": [
	        {"type": %q, "version": 2, "lang": %q, "src": "x", "err_node_id": "aaaaaaaaaaaaaaaaaaaaaaa3"},
	        {"type": "go", "to_node_id": "aaaaaaaaaaaaaaaaaaaaaaa3"}], "semaphors": []}},
	    {"id": "aaaaaaaaaaaaaaaaaaaaaaa3", "obj_type": 2, "title": "End",
	     "description": "", "x": 0, "y": 0, "extra": "{}", "options": null,
	     "condition": {"logics": [], "semaphors": []}}
	  ], "web_settings": [[], []]}
	}`, typ, lang))
}
