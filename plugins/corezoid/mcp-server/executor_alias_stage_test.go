package main

import (
	"strings"
	"testing"
)

// aliasStageServer mocks a workspace with two stages of one project:
// stage 100 (the session stage, no aliases) and stage 200 (holds folder 300
// and the alias "worker"). It records which stage the alias list asked for.
func aliasStageServer(t *testing.T, listedStages *[]float64) *Executor {
	t.Helper()
	_, e := mockAPIServer(t, func(ops []map[string]interface{}) interface{} {
		op := ops[0]
		var res map[string]interface{}
		switch {
		case op["obj"] == "folder" && op["type"] == "show":
			switch int(op["obj_id"].(float64)) {
			case 300:
				res = map[string]interface{}{"proc": "ok", "obj_id": 300.0, "obj_type": 0.0, "parent_obj_id": 200.0, "parent_obj_type": "stage"}
			case 200:
				res = map[string]interface{}{"proc": "ok", "obj_id": 200.0, "obj_type": 10.0, "parent_obj_id": 50.0, "parent_obj_type": "project"}
			case 100:
				res = map[string]interface{}{"proc": "ok", "obj_id": 100.0, "obj_type": 10.0, "parent_obj_id": 50.0, "parent_obj_type": "project"}
			default:
				res = map[string]interface{}{"proc": "error"}
			}
		case op["obj"] == "aliases" && op["type"] == "list":
			stage := op["stage_id"].(float64)
			*listedStages = append(*listedStages, stage)
			list := []interface{}{}
			if stage == 200 {
				list = append(list, map[string]interface{}{"short_name": "worker", "obj_id": 777.0})
			}
			res = map[string]interface{}{"proc": "ok", "list": list}
		default:
			res = map[string]interface{}{"proc": "ok"}
		}
		return map[string]interface{}{"request_proc": "ok", "ops": []interface{}{res}}
	})
	e.StageID = 100
	e.ProcessID = 1
	return e
}

func aliasCallProcess(alias string) string {
	return `{"obj_id":1,"parent_id":300,"title":"caller","scheme":{"nodes":[
		{"id":"aaaaaaaaaaaaaaaaaaaaaaaa","obj_type":0,"condition":{"logics":[
			{"type":"api_rpc","conv_id":"@` + alias + `","extra":{},"extra_type":{}}
		]}}]}}`
}

// The process lives in stage 200 while the session is bound to stage 100:
// the alias must be resolved in stage 200, where it exists.
func TestBeforeValidation_AliasResolvedInProcessStage(t *testing.T) {
	var listed []float64
	e := aliasStageServer(t, &listed)
	if err := e.BeforeValidation(aliasCallProcess("worker"), nil); err != nil {
		t.Fatalf("alias existing in the process's stage was rejected: %v", err)
	}
	if len(listed) != 1 || listed[0] != 200 {
		t.Fatalf("aliases listed in stages %v, want [200]", listed)
	}
}

// A genuinely missing alias names the stage searched and how to fix it.
func TestBeforeValidation_MissingAliasNamesSearchedStage(t *testing.T) {
	var listed []float64
	e := aliasStageServer(t, &listed)
	err := e.BeforeValidation(aliasCallProcess("nope"), nil)
	if err == nil {
		t.Fatal("expected missing-alias error")
	}
	msg := err.Error()
	for _, want := range []string{"'@nope'", "stage 200", "project 50", "session stage 100 was not searched", "create-alias"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q missing %q", msg, want)
		}
	}
}

// Without parent_id the session stage remains the fallback, and the error says so.
func TestBeforeValidation_AliasFallsBackToSessionStage(t *testing.T) {
	var listed []float64
	e := aliasStageServer(t, &listed)
	content := strings.Replace(aliasCallProcess("worker"), `"parent_id":300,`, "", 1)
	err := e.BeforeValidation(content, nil)
	if err == nil || !strings.Contains(err.Error(), "session stage 100") || !strings.Contains(err.Error(), "no parent_id") {
		t.Fatalf("want fallback error naming session stage 100, got %v", err)
	}
	if len(listed) != 1 || listed[0] != 100 {
		t.Fatalf("aliases listed in stages %v, want [100]", listed)
	}
}
