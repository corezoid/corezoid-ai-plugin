package main

import (
	"encoding/json"
	"fmt"
	"strings"
)

func (v *Executor) createTask(ref string, taskData map[string]interface{}) error {
	ops := []map[string]any{
		{
			"obj":     "task",
			"type":    "create",
			"action":  "user",
			"ref":     ref,
			"conv_id": v.ProcessID,
			"data":    taskData,
		},
	}
	if v.Debug {
		logger.Debug("Sending create task request")
	}
	// reqOnce, not req: creating a task starts a live process, and whatever
	// that process does to the outside world — charge a card, send a message,
	// call a partner API — is not something the user can undo from here. A
	// 429/503 is not proof the request was rejected, so a retry can deliver a
	// second copy of that side effect.
	//
	// Retrying was never as safe as it looked even with the `ref` guard:
	// Corezoid rejects a duplicate ref, so the retry's response was the
	// REJECTION, and the caller was told the task failed while the first
	// delivery was running. That reading pushes the user into an explicit
	// re-run — which mints a fresh ref and buys the duplicate execution the
	// retry was supposed to avoid.
	response, err := v.reqOnce("create_task", ops)
	if err != nil {
		// Probe only when the outcome is genuinely unknown. reqAttempts hands
		// back the decoded response alongside an op-level error, and a nil
		// response when the call never produced one — which is precisely the
		// difference between "the server answered, and the answer was no" and
		// "we never heard back". A lost response does not mean a rejected
		// request: Corezoid can accept the task and still fail to reply, and
		// `ref` is that task's server-side identity, so asking whether it
		// exists beats reporting a failure for work already running. A false
		// failure is what drives the user to re-run by hand — the duplicate
		// execution this whole path exists to avoid.
		//
		// A definitive rejection must never be probed away. The case that
		// makes it matter is a caller-supplied ref colliding with an earlier
		// run: create is refused as a duplicate, the probe would find that OLD
		// task, and reporting success would silently hand the caller somebody
		// else's result.
		if response == nil {
			if _, showErr := v.showTask(ref); showErr == nil {
				logger.Info("create_task gave no response for ref %s, but the task exists on the server — treating as created: %v", ref, err)
				return nil
			}
		}
		return fmt.Errorf("failed to create task: %w", err)
	}
	if opsArray, ok := response["ops"].([]interface{}); ok {
		for _, op := range opsArray {
			if opMap, ok := op.(map[string]interface{}); ok {
				if proc, ok := opMap["proc"].(string); !ok || proc != "ok" {
					errorMsg := "unknown error"
					if msg, ok := opMap["description"].(string); ok {
						errorMsg = msg
					}
					return fmt.Errorf("failed to create task code: %s", errorMsg)
				}
				return nil
			}
		}
	}
	return fmt.Errorf("failed to create task: no response from server")
}

func (v *Executor) showTask(ref string) (data map[string]interface{}, err error) {
	ops := []map[string]any{
		{
			"obj":     "task",
			"type":    "show",
			"action":  "user",
			"ref":     ref,
			"conv_id": v.ProcessID,
		},
	}
	if v.Debug {
		logger.Debug("Sending create task request")
	}
	response, err := v.req("show_task", ops)
	if err != nil {
		return nil, fmt.Errorf("failed to show task: %w", err)
	}
	if opsArray, ok := response["ops"].([]interface{}); ok {
		for _, op := range opsArray {
			if opMap, ok := op.(map[string]interface{}); ok {
				if proc, ok := opMap["proc"].(string); !ok || proc != "ok" {
					errorMsg := "unknown error"
					if msg, ok := opMap["description"].(string); ok {
						errorMsg = msg
					}
					return nil, fmt.Errorf("failed to show task code: %s", errorMsg)
				}
				return opMap, nil
			}
		}
	}
	return nil, fmt.Errorf("failed to find task: no response from server")
}

// aliasLookupScope picks the stage (and project) whose aliases a pushed process
// can call: the stage the process itself lives in, derived from its parent_id.
// The session stage is only a fallback — a project that keeps copies of the
// same tree in several stages has the alias in each stage, and checking the
// session stage instead rejected valid pushes with "alias does not exist".
// where describes the searched scope for error messages.
func (v *Executor) aliasLookupScope(jsonContent string) (stage, project int, where string) {
	parentID := extractParentIDFromJSON(jsonContent)
	var resolveErr error
	if parentID != 0 && v.APIUrl != "" {
		stage, project, resolveErr = resolveStageAndProjectFromFolder(v, parentID)
		if resolveErr == nil && stage != 0 {
			where = fmt.Sprintf("stage %d (project %d) — the stage this process belongs to, resolved from its parent_id %d", stage, project, parentID)
			if v.StageID != 0 && v.StageID != stage {
				where += fmt.Sprintf("; the session stage %d was not searched", v.StageID)
			}
			return stage, project, where
		}
	}
	if v.StageID == 0 {
		return 0, 0, ""
	}
	where = fmt.Sprintf("session stage %d", v.StageID)
	switch {
	case resolveErr != nil:
		where += fmt.Sprintf(" (the process's own stage could not be resolved from parent_id %d: %v)", parentID, resolveErr)
	case parentID == 0:
		where += " (the process file has no parent_id, so its own stage is unknown — re-pull it to record parent_id)"
	}
	return v.StageID, 0, where
}

// BeforeValidation validates the process JSON before deployment:
// checks that task data keys appear in params, detects self-references,
// and enforces the single-action-logic-per-node rule.
func (v *Executor) BeforeValidation(jsonContent string, taskData map[string]interface{}) error {
	var processData map[string]interface{}
	err := json.Unmarshal([]byte(jsonContent), &processData)
	if err != nil {
		return fmt.Errorf("error parsing JSON: %v", err)
	}
	params, _ := processData["params"].([]interface{})
	for name := range taskData {
		found := false
		for _, param := range params {
			paramMap, ok := param.(map[string]interface{})
			if !ok {
				continue
			}
			paramName, _ := paramMap["name"].(string)
			if paramName == name {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("task data key '%s' is not specified in the 'params' field of the process", name)
		}
	}
	nodes, err := getNodes(processData)
	if err != nil {
		return fmt.Errorf("error reading nodes: %v", err)
	}

	for _, node := range nodes {
		nodeMap, ok := node.(map[string]interface{})
		if !ok {
			continue
		}
		if condition, ok := nodeMap["condition"].(map[string]interface{}); ok {
			if logicsArray, ok := condition["logics"].([]interface{}); ok {
				actionCount := 0
				for _, logic := range logicsArray {
					if logicMap, ok := logic.(map[string]interface{}); ok {
						type1, _ := logicMap["type"].(string)
						if type1 == "api_copy" || type1 == "api_rpc" {
							if convID, ok := logicMap["conv_id"].(float64); ok && int(convID) == v.ProcessID {
								nodeID, _ := nodeMap["id"].(string)
								nodeTitle, _ := nodeMap["title"].(string)
								if nodeTitle == "" {
									nodeTitle = "(untitled)"
								}
								kindName := "Copy Task"
								if type1 == "api_rpc" {
									kindName = "Call a Process"
								}
								return fmt.Errorf(
									"self-reference blocked: node %q (id=%s) uses %s (type=%s, conv_id=%d) to send tasks into this same process.\n"+
										"This check cannot be bypassed with force=true — it is a pre-deployment validation, not a lint finding.\n"+
										"Fix: replace the self-copy node with a time-semaphore delay node (≥30s) followed by a bare `go` back to the loop entry point. "+
										"The task cycles in-place without spawning a new one. Run lint-process for a full analysis of this process.",
									nodeTitle, nodeID, kindName, type1, int(convID))
							}
						}
						if type1 != "go" && type1 != "go_if_const" {
							actionCount++
						}
					}
				}
				if actionCount > 1 {
					nodeID, _ := nodeMap["id"].(string)
					nodeTitle, _ := nodeMap["title"].(string)
					return fmt.Errorf("node '%s' (%s): condition.logics must not contain more than one action logic (types other than \"go\" and \"go_if_const\"). Found %d action logics.", nodeID, nodeTitle, actionCount)
				}
			}
		}
	}

	// Check that alias references in conv_id actually exist.
	type aliasRef struct {
		name     string
		nodeType string
	}
	var aliasRefs []aliasRef
	seenAlias := make(map[string]bool)
	for _, node := range nodes {
		nodeMap, ok := node.(map[string]interface{})
		if !ok {
			continue
		}
		if condition, ok := nodeMap["condition"].(map[string]interface{}); ok {
			if logicsArray, ok := condition["logics"].([]interface{}); ok {
				for _, logic := range logicsArray {
					if logicMap, ok := logic.(map[string]interface{}); ok {
						type1, _ := logicMap["type"].(string)
						if type1 != "api_copy" && type1 != "api_rpc" {
							continue
						}
						convID, ok := logicMap["conv_id"].(string)
						if !ok || !strings.HasPrefix(convID, "@") {
							continue
						}
						aliasName := convID[1:]
						if strings.Contains(aliasName, "{{") {
							continue
						}
						if !seenAlias[aliasName] {
							seenAlias[aliasName] = true
							aliasRefs = append(aliasRefs, aliasRef{name: aliasName, nodeType: type1})
						}
					}
				}
			}
		}
	}
	if len(aliasRefs) > 0 {
		if stage, project, where := v.aliasLookupScope(jsonContent); stage != 0 {
			existingAliases, err := v.listAliasesInStage(stage, project)
			if err != nil {
				return fmt.Errorf("alias validation failed while listing aliases of %s: %v", where, err)
			}
			for _, ref := range aliasRefs {
				if _, exists := existingAliases[ref.name]; !exists {
					return fmt.Errorf("node with type %s references alias '@%s' which does not exist in %s. "+
						"Aliases are stage-scoped and force=true does not bypass this check. "+
						"Fix: create the alias '@%s' in that stage (create-alias on the called process's file from the same stage), "+
						"or correct the alias name in the node", ref.nodeType, ref.name, where, ref.name)
				}
			}
		}
	}

	// Check that all {{env_var[@name]}} references point to existing env variables.
	if v.StageID != 0 {
		matches := reEnvVar.FindAllStringSubmatch(jsonContent, -1)
		seen := make(map[string]bool)
		var uniqueVarNames []string
		for _, m := range matches {
			varName := m[1]
			if !seen[varName] {
				seen[varName] = true
				uniqueVarNames = append(uniqueVarNames, varName)
			}
		}
		if len(uniqueVarNames) > 0 {
			existingVars, err := v.listEnvVarsByStage(v.StageID)
			if err != nil {
				return fmt.Errorf("env var validation failed: %v", err)
			}
			for _, varName := range uniqueVarNames {
				if _, exists := existingVars[varName]; !exists {
					return fmt.Errorf("env variable '@%s' referenced in process does not exist", varName)
				}
			}
		}
	}

	return nil
}
