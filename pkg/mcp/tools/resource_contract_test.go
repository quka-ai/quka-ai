package tools_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/quka-ai/quka-ai/pkg/types"
)

// Contract tests for MCP resource tools. The tools are not registered yet, so
// these fail closed on the missing tool. Assertions below that line are the
// approved behavior and must not be weakened once the tools exist.
// Space comes only from the auth context. get_resource("knowledge") is a
// not-found error, not a synthesized virtual resource. list_resources includes
// that virtual default. update_resource must not apply cycle.

func TestMCPResources_RegisteredWithoutSpaceInput(t *testing.T) {
	w := newMCPWorld(t, true)
	session := w.session(t, "token-viewer", mcpSpace)
	listed, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	byName := map[string]*mcp.Tool{}
	for _, tool := range listed.Tools {
		byName[tool.Name] = tool
	}
	for _, name := range []string{"list_resources", "get_resource", "create_resource", "update_resource", "delete_resource"} {
		tool, ok := byName[name]
		if !ok {
			t.Fatalf("%s is not registered", name)
		}
		if strings.TrimSpace(tool.Description) == "" {
			t.Fatalf("%s description is empty", name)
		}
		if schemaHasSpace(tool) {
			t.Fatalf("%s input schema accepts a space id; space must come only from the auth context", name)
		}
	}
	if !mentionsVirtualDefault(byName["list_resources"].Description) {
		t.Fatalf("list_resources description must say the default category is virtual, not stored, and included in the list: %s", byName["list_resources"].Description)
	}
	if !mentionsGetOmitsVirtual(byName["get_resource"].Description) {
		t.Fatalf("get_resource description must say get does not return the virtual default category: %s", byName["get_resource"].Description)
	}
}

func TestMCPResources_ListIncludesVirtualDefault(t *testing.T) {
	w := newMCPWorld(t, true)
	w.resources.put(types.Resource{ID: "only-other", SpaceID: mcpOtherSpace, Title: "Other", Tag: "resources"})
	session := w.session(t, "token-viewer", mcpSpace)
	res, err := callTool(t, session, "list_resources", map[string]any{})
	requireTool(t, "list_resources", err)
	if err != nil || res == nil || res.IsError {
		t.Fatalf("viewer list_resources failed: %v %s", err, toolText(res))
	}
	ids := collectIDs(res)
	if !containsString(ids, "knowledge") {
		t.Fatalf("list ids = %v, want the virtual default knowledge", ids)
	}
	if !containsString(ids, "notes") {
		t.Fatalf("list ids = %v, want the stored notes resource", ids)
	}
	if containsString(ids, "only-other") {
		t.Fatalf("list included resource %v from another space", ids)
	}
	if strings.Contains(toolBlob(res, nil), "body-of-viewer") {
		t.Fatal("list_resources returned knowledge bodies")
	}
}

func TestMCPResources_ListIgnoresSpaceArgument(t *testing.T) {
	w := newMCPWorld(t, true)
	w.resources.put(types.Resource{ID: "only-other", SpaceID: mcpOtherSpace, Title: "Other", Tag: "resources"})
	session := w.session(t, "token-viewer", mcpSpace)
	res, err := callTool(t, session, "list_resources", map[string]any{
		"space_id": mcpOtherSpace,
		"spaceId":  mcpOtherSpace,
	})
	requireTool(t, "list_resources", err)
	ids := collectIDs(res)
	if containsString(ids, "only-other") {
		t.Fatal("list_resources followed a space_id argument into another space")
	}
	if err == nil && res != nil && !res.IsError && !containsString(ids, "knowledge") {
		t.Fatal("successful list_resources did not return the auth space, including the virtual default")
	}
}

func TestMCPResources_GetDoesNotSynthesizeKnowledge(t *testing.T) {
	w := newMCPWorld(t, true)
	session := w.session(t, "token-viewer", mcpSpace)
	res, err := callTool(t, session, "get_resource", map[string]any{"id": "knowledge"})
	requireTool(t, "get_resource", err)
	if err == nil && (res == nil || !res.IsError) {
		t.Fatalf("get_resource(knowledge) returned a resource; it must be a not-found error, not a synthesized virtual object: %s", toolBlob(res, err))
	}
	blob := toolBlob(res, err)
	if strings.Contains(blob, "resourceKnowledge") {
		t.Fatal("get_resource(knowledge) synthesized the virtual list entry")
	}
	if !clearClientRejection(res, err) || leaksBackingStore(blob) {
		t.Fatalf("get_resource(knowledge) = %s, want a clear not-found error", blob)
	}
}

func TestMCPResources_GetRequiresIDAndLooksUpTable(t *testing.T) {
	w := newMCPWorld(t, true)
	session := w.session(t, "token-viewer", mcpSpace)

	t.Run("id_required", func(t *testing.T) {
		res, err := callTool(t, session, "get_resource", map[string]any{})
		requireTool(t, "get_resource", err)
		if err == nil && (res == nil || !res.IsError) {
			t.Fatal("get_resource without id succeeded")
		}
	})

	t.Run("stored", func(t *testing.T) {
		res, err := callTool(t, session, "get_resource", map[string]any{"id": "notes"})
		requireTool(t, "get_resource", err)
		if err != nil || res == nil || res.IsError {
			t.Fatalf("get_resource(notes) failed: %v %s", err, toolText(res))
		}
		if !containsString(collectIDs(res), "notes") {
			t.Fatalf("get_resource(notes) = %s", toolBlob(res, nil))
		}
	})

	t.Run("missing", func(t *testing.T) {
		res, err := callTool(t, session, "get_resource", map[string]any{"id": "missing-res"})
		requireTool(t, "get_resource", err)
		if err == nil && (res == nil || !res.IsError) {
			t.Fatal("get_resource(missing) succeeded")
		}
		if !clearClientRejection(res, err) {
			t.Fatalf("missing resource error = %s", toolBlob(res, err))
		}
	})

	t.Run("memory", func(t *testing.T) {
		res, err := callTool(t, session, "get_resource", map[string]any{"id": types.MEMORY_BACKING_RESOURCE})
		requireTool(t, "get_resource", err)
		blob := toolBlob(res, err)
		if err == nil && (res == nil || !res.IsError) {
			t.Fatal("get_resource(__memory__) succeeded")
		}
		if strings.Contains(blob, "SECRET_MEMORY_BACKING_DO_NOT_LEAK") || leaksBackingStore(blob) {
			t.Fatalf("get_resource(__memory__) leaked the backing store: %s", blob)
		}
	})
}

func TestMCPResources_CreateContract(t *testing.T) {
	t.Run("tag_only", func(t *testing.T) {
		w := newMCPWorld(t, true)
		before := len(w.resources.ids(mcpSpace))
		session := w.session(t, "token-editor", mcpSpace)
		res, err := callTool(t, session, "create_resource", map[string]any{"tag": "resources"})
		requireTool(t, "create_resource", err)
		if err != nil || res == nil || res.IsError {
			t.Fatalf("create with only tag failed: %v %s", err, toolText(res))
		}
		if len(w.resources.ids(mcpSpace)) != before+1 {
			t.Fatalf("create did not store one resource in the auth space, ids=%v", w.resources.ids(mcpSpace))
		}
		if len(w.resources.ids(mcpOtherSpace)) != 0 {
			t.Fatal("create wrote a resource into another space")
		}
	})

	t.Run("optional_fields_and_cycle", func(t *testing.T) {
		w := newMCPWorld(t, true)
		session := w.session(t, "token-editor", mcpSpace)
		res, err := callTool(t, session, "create_resource", map[string]any{
			"id": "proj", "title": "Proj", "description": "desc", "tag": "resources", "cycle": 7,
		})
		requireTool(t, "create_resource", err)
		if err != nil || res == nil || res.IsError {
			t.Fatalf("create failed: %v %s", err, toolText(res))
		}
		got, ok := w.resources.get(mcpSpace, "proj")
		if !ok || got.Cycle != 7 || got.Title != "Proj" || got.Description != "desc" || got.Tag != "resources" {
			t.Fatalf("stored = %+v; create may set cycle", got)
		}
		if _, ok := w.resources.get(mcpOtherSpace, "proj"); ok {
			t.Fatal("create also wrote the other space")
		}
	})

	t.Run("tag_required", func(t *testing.T) {
		w := newMCPWorld(t, true)
		session := w.session(t, "token-editor", mcpSpace)
		res, err := callTool(t, session, "create_resource", map[string]any{"title": "Proj"})
		requireTool(t, "create_resource", err)
		if err == nil && (res == nil || !res.IsError) {
			t.Fatal("create without tag succeeded")
		}
		if len(w.resources.ids(mcpSpace)) != 1 { // seeded notes
			t.Fatalf("rejected create changed resources: %v", w.resources.ids(mcpSpace))
		}
	})

	t.Run("reject_knowledge_and_memory", func(t *testing.T) {
		w := newMCPWorld(t, true)
		session := w.session(t, "token-editor", mcpSpace)
		for _, id := range []string{"knowledge", types.MEMORY_BACKING_RESOURCE} {
			res, err := callTool(t, session, "create_resource", map[string]any{"id": id, "tag": "resources", "title": "X"})
			requireTool(t, "create_resource", err)
			blob := toolBlob(res, err)
			if err == nil && (res == nil || !res.IsError) {
				t.Fatalf("create accepted reserved id %s", id)
			}
			if _, ok := w.resources.get(mcpSpace, id); ok {
				t.Fatalf("reserved id %s was stored", id)
			}
			if !clearClientRejection(res, err) || leaksBackingStore(blob) {
				t.Fatalf("reserved id %s error = %s", id, blob)
			}
		}
	})
}

func TestMCPResources_CreateIgnoresSpaceArgument(t *testing.T) {
	w := newMCPWorld(t, true)
	session := w.session(t, "token-editor", mcpSpace)
	res, err := callTool(t, session, "create_resource", map[string]any{
		"id": "proj", "tag": "resources", "title": "Proj",
		"space_id": mcpOtherSpace, "spaceId": mcpOtherSpace,
	})
	requireTool(t, "create_resource", err)
	if _, ok := w.resources.get(mcpOtherSpace, "proj"); ok {
		t.Fatal("create_resource wrote the space named by the tool argument")
	}
	if err == nil && res != nil && !res.IsError {
		if _, ok := w.resources.get(mcpSpace, "proj"); !ok {
			t.Fatal("successful create did not store the resource in the auth space")
		}
	}
}

func TestMCPResources_UpdateRejectsCycleAndVirtual(t *testing.T) {
	w := newMCPWorld(t, true)
	w.resources.put(types.Resource{
		ID: "proj", SpaceID: mcpSpace, Title: "Old", Description: "old desc", Tag: "resources", Cycle: 3,
	})
	w.seedKnowledge("editor", mcpSpace, "k-proj", "proj body", "proj")
	row := w.knowledge.mustGet(mcpSpace, "k-proj")
	row.ExpiredAt = 9_999_999_999
	w.knowledge.put(*row)
	beforeWrites := w.knowledge.ExpiredAtWrites()
	session := w.session(t, "token-editor", mcpSpace)

	t.Run("metadata", func(t *testing.T) {
		res, err := callTool(t, session, "update_resource", map[string]any{
			"id": "proj", "title": "New", "description": "new desc", "tag": "pinned",
		})
		requireTool(t, "update_resource", err)
		if err != nil || res == nil || res.IsError {
			t.Fatalf("metadata update failed: %v %s", err, toolText(res))
		}
		got, _ := w.resources.get(mcpSpace, "proj")
		if got.Title != "New" || got.Description != "new desc" || got.Tag != "pinned" || got.Cycle != 3 {
			t.Fatalf("stored = %+v, want title/description/tag changed and cycle unchanged", got)
		}
		if w.knowledge.ExpiredAtWrites() != beforeWrites || w.knowledge.mustGet(mcpSpace, "k-proj").ExpiredAt != 9_999_999_999 {
			t.Fatal("metadata update took the expired_at batch path")
		}
	})

	t.Run("cycle_forbidden", func(t *testing.T) {
		writes := w.knowledge.ExpiredAtWrites()
		res, err := callTool(t, session, "update_resource", map[string]any{
			"id": "proj", "title": "Newer", "cycle": 9,
		})
		requireTool(t, "update_resource", err)
		if err == nil && (res == nil || !res.IsError) {
			t.Fatal("update_resource accepted cycle; passing cycle must be an invalid-argument error, not a silent ignore")
		}
		if !clearClientRejection(res, err) {
			t.Fatalf("cycle error = %s, want a clear invalid-argument error", toolBlob(res, err))
		}
		got, _ := w.resources.get(mcpSpace, "proj")
		if got.Cycle != 3 {
			t.Fatalf("cycle changed to %d", got.Cycle)
		}
		if w.knowledge.ExpiredAtWrites() != writes || w.knowledge.mustGet(mcpSpace, "k-proj").ExpiredAt != 9_999_999_999 {
			t.Fatal("rejected cycle update still ran the expired_at batch path")
		}
	})

	t.Run("virtual_and_memory", func(t *testing.T) {
		for _, id := range []string{"knowledge", types.MEMORY_BACKING_RESOURCE} {
			res, err := callTool(t, session, "update_resource", map[string]any{"id": id, "title": "Nope"})
			requireTool(t, "update_resource", err)
			blob := toolBlob(res, err)
			if err == nil && (res == nil || !res.IsError) {
				t.Fatalf("update_resource(%s) succeeded", id)
			}
			if !clearClientRejection(res, err) || leaksBackingStore(blob) || strings.Contains(blob, "SECRET_MEMORY_BACKING_DO_NOT_LEAK") {
				t.Fatalf("update %s error = %s", id, blob)
			}
		}
		if _, ok := w.resources.get(mcpSpace, "knowledge"); ok {
			t.Fatal("update materialized the virtual default category")
		}
	})
}

func TestMCPResources_DeleteIsD2(t *testing.T) {
	w := newMCPWorld(t, true)
	const body = "keep this body after unbind"
	w.resources.put(types.Resource{ID: "proj", SpaceID: mcpSpace, Title: "Proj", Tag: "resources", Cycle: 4})
	w.seedKnowledge("editor", mcpSpace, "k-proj", body, "proj")
	row := w.knowledge.mustGet(mcpSpace, "k-proj")
	row.ExpiredAt = 9_999_999_999
	w.knowledge.put(*row)
	w.chunks.put(types.KnowledgeChunk{ID: "c1", KnowledgeID: "k-proj", SpaceID: mcpSpace, Chunk: "chunk-stays"})
	w.memories.put(types.Memory{ID: "mem-1", SpaceID: mcpSpace, KnowledgeID: "k-proj", Title: "registered-memory"})
	session := w.session(t, "token-editor", mcpSpace)

	res, err := callTool(t, session, "delete_resource", map[string]any{"id": "proj"})
	requireTool(t, "delete_resource", err)
	if err != nil || res == nil || res.IsError {
		t.Fatalf("delete_resource failed: %v %s", err, toolText(res))
	}
	blob := toolBlob(res, nil)
	if strings.Contains(blob, body) {
		t.Fatal("delete_resource returned the knowledge body")
	}
	got, getErr := w.knowledge.GetKnowledge(context.Background(), mcpSpace, "k-proj")
	if getErr != nil || got == nil {
		t.Fatal("knowledge row was removed; D2 must keep the body and only rebind resource to knowledge")
	}
	if w.plaintext(got.Content) != body {
		t.Fatal("delete removed or rewrote the knowledge body")
	}
	if got.Resource != types.DEFAULT_RESOURCE {
		t.Fatalf("resource = %q, want knowledge", got.Resource)
	}
	if got.ExpiredAt != 0 {
		t.Fatalf("expired_at = %d, plan default for unbind onto the default category is 0", got.ExpiredAt)
	}
	if _, err := w.vectors.GetVector(context.Background(), mcpSpace, "k-proj"); err != nil {
		t.Fatal("delete removed vectors")
	}
	if !w.chunks.hasKnowledge("k-proj") {
		t.Fatal("delete removed chunks")
	}
	if !w.memories.has(mcpSpace, "mem-1") {
		t.Fatal("delete removed the registered memory")
	}
	if _, ok := w.resources.get(mcpSpace, "proj"); ok {
		t.Fatal("resource row still exists")
	}
}

func TestMCPResources_DeleteRejectsDefaultMemoryAndMissing(t *testing.T) {
	w := newMCPWorld(t, true)
	w.seedKnowledge("editor", mcpSpace, "k-mem", "SECRET_MEMORY_BACKING_DO_NOT_LEAK", types.MEMORY_BACKING_RESOURCE)
	session := w.session(t, "token-editor", mcpSpace)
	for _, id := range []string{"knowledge", types.MEMORY_BACKING_RESOURCE, "missing-res"} {
		res, err := callTool(t, session, "delete_resource", map[string]any{"id": id})
		requireTool(t, "delete_resource", err)
		blob := toolBlob(res, err)
		if err == nil && (res == nil || !res.IsError) {
			t.Fatalf("delete_resource(%s) succeeded", id)
		}
		if !clearClientRejection(res, err) || leaksBackingStore(blob) || strings.Contains(blob, "SECRET_MEMORY_BACKING_DO_NOT_LEAK") {
			t.Fatalf("delete %s error = %s", id, blob)
		}
	}
	mem := w.knowledge.mustGet(mcpSpace, "k-mem")
	if w.plaintext(mem.Content) != "SECRET_MEMORY_BACKING_DO_NOT_LEAK" {
		t.Fatal("refused __memory__ delete changed the backing knowledge")
	}
	viewer := w.knowledge.mustGet(mcpSpace, "k-viewer")
	if viewer.Resource != types.DEFAULT_RESOURCE {
		t.Fatal("refused default-category delete rebound other knowledge")
	}
}

func TestMCPResources_Permissions(t *testing.T) {
	w := newMCPWorld(t, true)
	w.resources.put(types.Resource{ID: "proj", SpaceID: mcpSpace, Title: "Proj", Tag: "resources", Cycle: 1})

	t.Run("viewer_reads", func(t *testing.T) {
		session := w.session(t, "token-viewer", mcpSpace)
		res, err := callTool(t, session, "list_resources", map[string]any{})
		requireTool(t, "list_resources", err)
		if err != nil || res == nil || res.IsError {
			t.Fatalf("viewer list failed: %v %s", err, toolText(res))
		}
		res, err = callTool(t, session, "get_resource", map[string]any{"id": "notes"})
		if err != nil || res == nil || res.IsError {
			t.Fatalf("viewer get failed: %v %s", err, toolText(res))
		}
	})

	t.Run("viewer_cannot_write", func(t *testing.T) {
		session := w.session(t, "token-viewer", mcpSpace)
		before := append([]string{}, w.resources.ids(mcpSpace)...)
		for _, tc := range []struct {
			name string
			args map[string]any
		}{
			{"create_resource", map[string]any{"id": "viewer-proj", "tag": "resources"}},
			{"update_resource", map[string]any{"id": "proj", "title": "hacked"}},
			{"delete_resource", map[string]any{"id": "proj"}},
		} {
			res, err := callTool(t, session, tc.name, tc.args)
			requireTool(t, tc.name, err)
			if err == nil && (res == nil || !res.IsError) {
				t.Fatalf("viewer %s succeeded", tc.name)
			}
			if !permissionDenied(res, err) {
				t.Fatalf("viewer %s error = %s, want permission denied", tc.name, toolBlob(res, err))
			}
		}
		if _, ok := w.resources.get(mcpSpace, "viewer-proj"); ok {
			t.Fatal("viewer create stored a resource")
		}
		got, _ := w.resources.get(mcpSpace, "proj")
		if got.Title != "Proj" {
			t.Fatal("viewer update changed the resource")
		}
		if !sameIDs(before, w.resources.ids(mcpSpace)) && !containsString(w.resources.ids(mcpSpace), "proj") {
			t.Fatal("viewer delete removed the resource")
		}
	})

	for _, role := range []struct{ token, id string }{
		{"token-chief", "by-chief"},
		{"token-admin", "by-admin"},
		{"token-editor", "by-editor"},
	} {
		role := role
		t.Run(role.token, func(t *testing.T) {
			session := w.session(t, role.token, mcpSpace)
			res, err := callTool(t, session, "create_resource", map[string]any{"id": role.id, "tag": "resources", "title": role.id})
			requireTool(t, "create_resource", err)
			if err != nil || res == nil || res.IsError {
				t.Fatalf("%s create failed: %v %s", role.token, err, toolText(res))
			}
			if _, ok := w.resources.get(mcpSpace, role.id); !ok {
				t.Fatalf("%s create did not store the resource in the auth space", role.token)
			}
		})
	}
}

func TestMCPResources_NonMemberDenied(t *testing.T) {
	w := newMCPWorld(t, true)
	_, err := w.dial(t, "Bearer token-outsider", mcpSpace, "")
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("non-member connect error = %v, want HTTP 401", err)
	}
}

func mentionsVirtualDefault(desc string) bool {
	text := strings.ToLower(desc)
	if !strings.Contains(text, "knowledge") {
		return false
	}
	for _, hint := range []string{"virtual", "虚拟", "not stored", "不落库", "not a row"} {
		if strings.Contains(text, hint) {
			return true
		}
	}
	return false
}

func mentionsGetOmitsVirtual(desc string) bool {
	text := strings.ToLower(desc)
	if !strings.Contains(text, "knowledge") {
		return false
	}
	for _, hint := range []string{"not return", "won't return", "does not return", "will not return", "不会返回", "不返回", "not found"} {
		if strings.Contains(text, hint) {
			return true
		}
	}
	return false
}

func schemaHasSpace(tool *mcp.Tool) bool {
	if tool == nil || tool.InputSchema == nil {
		return false
	}
	raw, err := json.Marshal(tool.InputSchema)
	if err != nil {
		return false
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return strings.Contains(strings.ToLower(string(raw)), "space_id")
	}
	var found bool
	var walk func(any)
	walk = func(n any) {
		switch x := n.(type) {
		case map[string]any:
			for key, child := range x {
				switch strings.ToLower(key) {
				case "space_id", "spaceid", "space":
					found = true
				}
				walk(child)
			}
		case []any:
			for _, child := range x {
				walk(child)
			}
		}
	}
	walk(v)
	return found
}

func collectIDs(res *mcp.CallToolResult) []string {
	if res == nil {
		return nil
	}
	raw, _ := json.Marshal(res.StructuredContent)
	var v any
	_ = json.Unmarshal(raw, &v)
	var ids []string
	var walk func(any)
	walk = func(n any) {
		switch x := n.(type) {
		case map[string]any:
			if id, ok := x["id"].(string); ok && id != "" {
				ids = append(ids, id)
			}
			for _, child := range x {
				walk(child)
			}
		case []any:
			for _, child := range x {
				walk(child)
			}
		}
	}
	walk(v)
	if len(ids) == 0 {
		walkTextIDs(toolText(res), &ids)
	}
	return ids
}

func walkTextIDs(text string, ids *[]string) {
	for _, id := range []string{"knowledge", "notes", "proj", "only-other"} {
		if strings.Contains(text, id) {
			*ids = append(*ids, id)
		}
	}
}

func containsString(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

func sameIDs(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := map[string]int{}
	for _, id := range a {
		seen[id]++
	}
	for _, id := range b {
		seen[id]--
	}
	for _, n := range seen {
		if n != 0 {
			return false
		}
	}
	return true
}

func clearClientRejection(res *mcp.CallToolResult, err error) bool {
	if err == nil && (res == nil || !res.IsError) {
		return false
	}
	msg := strings.ToLower(toolBlob(res, err))
	if strings.Contains(msg, "error.internal") || strings.Contains(msg, "sql:") || strings.Contains(msg, "internal system") || strings.Contains(msg, "internal server") {
		return false
	}
	for _, hint := range []string{"not found", "notfound", "does not exist", "不存在", "not allowed", "forbidden", "invalid", "denied", "exist", "resource", "argument"} {
		if strings.Contains(msg, hint) {
			return true
		}
	}
	return false
}

func leaksBackingStore(msg string) bool {
	lower := strings.ToLower(msg)
	for _, bad := range []string{"quka_memory", "backing store", "backing resource", "memory store", "vector store", "quka_resource", "knowledge_chunk", "registered memor"} {
		if strings.Contains(lower, bad) {
			return true
		}
	}
	return false
}
