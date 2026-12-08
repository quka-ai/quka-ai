package pi

import (
	"encoding/json"
	"strings"
)

// MVP MCP tools. Names are the ones already registered on POST /api/v1/mcp.
// search_knowledges is the registered name (the landing plan's search_knowledge).
// update_knowledge and resource writes stay out until a later phase.
var allowlist = map[string]struct{}{
	"search_knowledges": {},
	"get_knowledge":     {},
	"create_knowledge":  {},
	"list_resources":    {},
	"get_resource":      {},
}

// excludedTools is passed to pi --exclude-tools. MCP names are listed again
// because --exclude-tools also filters MCP tools, and --tools mcp__quka__*
// would otherwise keep update/delete.
var excludedTools = []string{
	"bash", "powershell", "read", "write", "edit", "grep", "find", "ls",
	"codemode", "tool_search",
	"create_resource", "update_resource", "delete_resource",
	"update_knowledge", "__memory__",
	"mcp__quka__create_resource", "mcp__quka__update_resource", "mcp__quka__delete_resource",
	"mcp__quka__update_knowledge", "mcp__quka____memory__",
}

// canonicalTool strips an MCP prefix (mcp__<server>__<tool>) down to the tool
// name. __memory__ has an empty suffix and stays unchanged so it is rejected.
func canonicalTool(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	const marker = "__"
	if i := strings.LastIndex(name, marker); i >= 0 {
		base := name[i+len(marker):]
		if base != "" {
			return base
		}
	}
	return name
}

func toolAllowed(name string) bool {
	_, ok := allowlist[canonicalTool(name)]
	return ok
}

func disallowedTools(names []string) []string {
	var bad []string
	for _, name := range names {
		if !toolAllowed(name) {
			bad = append(bad, name)
		}
	}
	return bad
}

// toolsFromState reads get_state data.tools. present is false when the
// process did not advertise a list (real pi's get_state may omit it). An
// empty list is present and allowed. Any name outside the allowlist is not.
func toolsFromState(raw []byte) (present bool, names []string, err error) {
	var env struct {
		Success bool            `json:"success"`
		Data    json.RawMessage `json:"data"`
		Error   string          `json:"error"`
	}
	if err = json.Unmarshal(raw, &env); err != nil {
		return false, nil, err
	}
	if !env.Success {
		if env.Error == "" {
			env.Error = "get_state failed"
		}
		return false, nil, errString(env.Error)
	}
	if len(env.Data) == 0 || string(env.Data) == "null" {
		return false, nil, nil
	}
	var data struct {
		Tools json.RawMessage `json:"tools"`
	}
	if err = json.Unmarshal(env.Data, &data); err != nil {
		return false, nil, err
	}
	if len(data.Tools) == 0 || string(data.Tools) == "null" {
		return false, nil, nil
	}
	var objects []struct {
		Name string `json:"name"`
	}
	if err = json.Unmarshal(data.Tools, &objects); err == nil {
		named := false
		for _, obj := range objects {
			if obj.Name != "" {
				named = true
				names = append(names, obj.Name)
			}
		}
		if named || string(data.Tools) == "[]" {
			return true, names, nil
		}
	}
	var list []string
	if err = json.Unmarshal(data.Tools, &list); err != nil {
		return false, nil, err
	}
	return true, list, nil
}

type errString string

func (e errString) Error() string { return string(e) }
