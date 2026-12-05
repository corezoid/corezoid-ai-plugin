package main

import "testing"

// Current Corezoid versions return obj_type as a string and no "obj" key in a
// folder listing. ListFolder must still tell folders, processes and state
// diagrams apart.
func TestListFolder_StringObjType(t *testing.T) {
	_, e := mockAPIServer(t, func(ops []map[string]interface{}) interface{} {
		return map[string]interface{}{
			"request_proc": "ok",
			"ops": []interface{}{
				map[string]interface{}{
					"proc": "ok", "obj": "folder", "obj_id": float64(100),
					"list": []interface{}{
						map[string]interface{}{"obj_id": float64(101), "obj_type": "folder", "title": "folder-a"},
						map[string]interface{}{"obj_id": float64(102), "obj_type": "conv", "conv_type": "process",
							"title": "process-b", "status": "active", "is_deployed": true},
						map[string]interface{}{"obj_id": float64(103), "obj_type": "conv", "conv_type": "state",
							"title": "state-c", "status": "active"},
					},
				},
			},
		}
	})

	children, err := e.ListFolder(100)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(children) != 3 {
		t.Fatalf("expected 3 children, got %d", len(children))
	}
	want := []struct {
		obj, conv string
		id        int
	}{{"folder", "", 101}, {"conv", "process", 102}, {"conv", "state", 103}}
	for i, w := range want {
		c := children[i]
		if c.Obj != w.obj || c.ConvType != w.conv || c.ObjID != w.id {
			t.Errorf("child[%d] = {Obj:%q ConvType:%q ObjID:%d}, want {%q %q %d}", i, c.Obj, c.ConvType, c.ObjID, w.obj, w.conv, w.id)
		}
	}
	if !children[1].IsDeployed {
		t.Errorf("child[1].IsDeployed = false, want true")
	}
}

// The older shape (obj + numeric obj_type) keeps working unchanged.
func TestListFolder_LegacyObjAndNumericObjType(t *testing.T) {
	_, e := mockAPIServer(t, func(ops []map[string]interface{}) interface{} {
		return map[string]interface{}{
			"request_proc": "ok",
			"ops": []interface{}{
				map[string]interface{}{
					"proc": "ok",
					"list": []interface{}{
						map[string]interface{}{"obj": "folder", "obj_id": float64(10), "obj_type": float64(0), "title": "f"},
						map[string]interface{}{"obj": "conv", "obj_id": float64(11), "obj_type": float64(1), "conv_type": "process", "title": "p"},
					},
				},
			},
		}
	})

	children, err := e.ListFolder(1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(children) != 2 || children[0].Obj != "folder" || children[1].Obj != "conv" || children[1].ObjType != 1 {
		t.Fatalf("children = %+v, want folder then conv with ObjType 1", children)
	}
}
