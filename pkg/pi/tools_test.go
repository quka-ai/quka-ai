package pi

import "testing"

func TestToolAllowedMVPNames(t *testing.T) {
	for _, name := range []string{
		"search_knowledges",
		"get_knowledge",
		"create_knowledge",
		"list_resources",
		"get_resource",
		"mcp__quka__search_knowledges",
		"mcp__quka__create_knowledge",
	} {
		if !toolAllowed(name) {
			t.Fatalf("expected %s to be allowed", name)
		}
	}
	for _, name := range []string{
		"bash", "powershell", "read", "write", "edit", "grep", "find", "ls",
		"codemode", "tool_search",
		"create_resource", "update_resource", "delete_resource",
		"update_knowledge", "__memory__",
		"mcp__quka__update_knowledge",
		"",
	} {
		if toolAllowed(name) {
			t.Fatalf("expected %s to be rejected", name)
		}
	}
}

func TestToolsFromState(t *testing.T) {
	raw := []byte(`{"type":"response","command":"get_state","success":true,"data":{"tools":[{"name":"search_knowledges"},{"name":"bash"}],"sessionFile":null}}`)
	present, names, err := toolsFromState(raw)
	if err != nil || !present {
		t.Fatalf("present=%v err=%v", present, err)
	}
	bad := disallowedTools(names)
	if len(bad) != 1 || bad[0] != "bash" {
		t.Fatalf("disallowed = %v", bad)
	}

	present, _, err = toolsFromState([]byte(`{"success":true,"data":{"sessionFile":null}}`))
	if err != nil || present {
		t.Fatalf("missing tools list should not be treated as advertised, present=%v err=%v", present, err)
	}
}
