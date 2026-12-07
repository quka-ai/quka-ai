package tools_test

import (
	"net/http"
	"testing"

	"github.com/quka-ai/quka-ai/pkg/types"
)

// create_knowledge / update_knowledge already accept a resource field.
// These tests lock the approved binding rules: a real row, the virtual
// default, or an omitted value is allowed; a nonexistent non-default id is
// not; the tool argument beats X-Resource; __memory__ stays forbidden.
// Space still comes only from the auth context.

func TestMCPKnowledgeBind_AllowsTableIDDefaultAndOmit(t *testing.T) {
	w := newMCPWorld(t, true)
	w.resources.put(types.Resource{ID: "diary", SpaceID: mcpSpace, Title: "Diary", Tag: "resources"})
	session := w.session(t, "token-editor", mcpSpace)

	t.Run("table_id", func(t *testing.T) {
		res, err := callTool(t, session, "create_knowledge", map[string]any{
			"content": "bound to diary", "resource": "diary",
		})
		if err != nil || res == nil || res.IsError {
			t.Fatalf("create onto an existing resource failed: %v %s", err, toolText(res))
		}
		id := stringField(t, structuredMap(t, res), "id")
		if got := w.knowledge.mustGet(mcpSpace, id); got.Resource != "diary" {
			t.Fatalf("resource = %q, want diary", got.Resource)
		}
	})

	t.Run("explicit_default", func(t *testing.T) {
		res, err := callTool(t, session, "create_knowledge", map[string]any{
			"content": "bound to default", "resource": "knowledge",
		})
		if err != nil || res == nil || res.IsError {
			t.Fatalf("create with resource knowledge failed: %v %s", err, toolText(res))
		}
		id := stringField(t, structuredMap(t, res), "id")
		if got := w.knowledge.mustGet(mcpSpace, id); got.Resource != types.DEFAULT_RESOURCE {
			t.Fatalf("resource = %q, want knowledge", got.Resource)
		}
	})

	t.Run("omit", func(t *testing.T) {
		res, err := callTool(t, session, "create_knowledge", map[string]any{"content": "omitted resource"})
		if err != nil || res == nil || res.IsError {
			t.Fatalf("create without resource failed: %v %s", err, toolText(res))
		}
		id := stringField(t, structuredMap(t, res), "id")
		if got := w.knowledge.mustGet(mcpSpace, id); got.Resource != types.DEFAULT_RESOURCE {
			t.Fatalf("resource = %q, want knowledge", got.Resource)
		}
	})
}

func TestMCPKnowledgeBind_ParameterBeatsHeader(t *testing.T) {
	w := newMCPWorld(t, true)
	w.resources.put(types.Resource{ID: "diary", SpaceID: mcpSpace, Title: "Diary", Tag: "resources"})

	t.Run("argument_wins", func(t *testing.T) {
		session := w.sessionHeaders(t, "token-editor", mcpSpace, http.Header{"X-Resource": []string{"missing-res"}})
		res, err := callTool(t, session, "create_knowledge", map[string]any{
			"content": "param wins", "resource": "diary",
		})
		if err != nil || res == nil || res.IsError {
			t.Fatalf("resource argument lost to X-Resource: %v %s", err, toolText(res))
		}
		id := stringField(t, structuredMap(t, res), "id")
		if got := w.knowledge.mustGet(mcpSpace, id); got.Resource != "diary" {
			t.Fatalf("resource = %q, want diary from the argument", got.Resource)
		}
	})

	t.Run("header_used_when_argument_omitted", func(t *testing.T) {
		session := w.sessionHeaders(t, "token-editor", mcpSpace, http.Header{"X-Resource": []string{"notes"}})
		res, err := callTool(t, session, "create_knowledge", map[string]any{"content": "header resource"})
		if err != nil || res == nil || res.IsError {
			t.Fatalf("omitted resource did not use X-Resource: %v %s", err, toolText(res))
		}
		id := stringField(t, structuredMap(t, res), "id")
		if got := w.knowledge.mustGet(mcpSpace, id); got.Resource != "notes" {
			t.Fatalf("resource = %q, want notes from X-Resource", got.Resource)
		}
	})
}

func TestMCPKnowledgeBind_InvalidArgumentBeatsValidHeader(t *testing.T) {
	w := newMCPWorld(t, true)
	session := w.sessionHeaders(t, "token-editor", mcpSpace, http.Header{"X-Resource": []string{"notes"}})
	before := w.knowledge.ids()
	res, err := callTool(t, session, "create_knowledge", map[string]any{
		"content": "bad arg", "resource": "missing-res",
	})
	if err == nil && (res == nil || !res.IsError) {
		t.Fatal("create accepted a nonexistent resource argument even though X-Resource named a real one; the argument must win and be rejected")
	}
	if len(w.knowledge.createdSince(before)) != 0 {
		t.Fatal("rejected create stored a knowledge row")
	}
	if !clearClientRejection(res, err) {
		t.Fatalf("error = %s, want a clear resource not-found/invalid error", toolBlob(res, err))
	}
}

func TestMCPKnowledgeBind_RejectsUnknownResource(t *testing.T) {
	w := newMCPWorld(t, true)
	session := w.session(t, "token-editor", mcpSpace)
	before := w.knowledge.ids()
	res, err := callTool(t, session, "create_knowledge", map[string]any{
		"content": "missing", "resource": "missing-res",
	})
	if err == nil && (res == nil || !res.IsError) {
		t.Fatal("create_knowledge accepted a nonexistent non-default resource")
	}
	if len(w.knowledge.createdSince(before)) != 0 {
		t.Fatal("rejected create stored a row")
	}
	if !clearClientRejection(res, err) || leaksBackingStore(toolBlob(res, err)) {
		t.Fatalf("error = %s", toolBlob(res, err))
	}

	res, err = callTool(t, w.session(t, "token-viewer", mcpSpace), "update_knowledge", map[string]any{
		"id": "k-viewer", "resource": "missing-res",
	})
	requireTool(t, "update_knowledge", err)
	if err == nil && (res == nil || !res.IsError) {
		t.Fatal("update_knowledge accepted a nonexistent non-default resource")
	}
	got := w.knowledge.mustGet(mcpSpace, "k-viewer")
	if got.Resource != types.DEFAULT_RESOURCE || w.plaintext(got.Content) != "body-of-viewer" {
		t.Fatal("rejected rebind changed the knowledge")
	}
}

func TestMCPKnowledgeBind_CreateRejectsMemory(t *testing.T) {
	w := newMCPWorld(t, true)
	session := w.session(t, "token-editor", mcpSpace)
	before := w.knowledge.ids()
	res, err := callTool(t, session, "create_knowledge", map[string]any{
		"content": "no memory", "resource": types.MEMORY_BACKING_RESOURCE,
	})
	blob := toolBlob(res, err)
	if err == nil && (res == nil || !res.IsError) {
		t.Fatal("create_knowledge accepted resource __memory__")
	}
	if len(w.knowledge.createdSince(before)) != 0 {
		t.Fatal("rejected __memory__ create stored a row")
	}
	if leaksBackingStore(blob) {
		t.Fatalf("error leaked the backing store: %s", blob)
	}
}

func TestMCPKnowledgeBind_RebindToAnotherAndDefault(t *testing.T) {
	w := newMCPWorld(t, true)
	w.resources.put(types.Resource{ID: "diary", SpaceID: mcpSpace, Title: "Diary", Tag: "resources"})
	session := w.session(t, "token-viewer", mcpSpace)
	res, err := callTool(t, session, "update_knowledge", map[string]any{"id": "k-viewer", "resource": "diary"})
	requireTool(t, "update_knowledge", err)
	if err != nil || res == nil || res.IsError {
		t.Fatalf("rebind to an existing resource failed: %v %s", err, toolText(res))
	}
	if got := w.knowledge.mustGet(mcpSpace, "k-viewer"); got.Resource != "diary" || w.plaintext(got.Content) != "body-of-viewer" {
		t.Fatal("rebind cleared the body or missed the resource")
	}
	res, err = callTool(t, session, "update_knowledge", map[string]any{"id": "k-viewer", "resource": "knowledge"})
	if err != nil || res == nil || res.IsError {
		t.Fatalf("rebind back to knowledge failed: %v %s", err, toolText(res))
	}
	if got := w.knowledge.mustGet(mcpSpace, "k-viewer"); got.Resource != types.DEFAULT_RESOURCE {
		t.Fatalf("resource = %q, want knowledge", got.Resource)
	}
}

func TestMCPKnowledgeBind_GhostTitleUpdateKeepsResource(t *testing.T) {
	w := newMCPWorld(t, true)
	w.seedKnowledge("viewer", mcpSpace, "k-ghost", "ghost body", "ghost-res")
	session := w.session(t, "token-viewer", mcpSpace)
	got, err := callTool(t, session, "get_knowledge", map[string]any{"id": "k-ghost"})
	if err != nil || got == nil || got.IsError {
		t.Fatalf("get_knowledge hid an entry whose resource is a ghost id: %v %s", err, toolText(got))
	}
	res, err := callTool(t, session, "update_knowledge", map[string]any{"id": "k-ghost", "title": "renamed ghost"})
	requireTool(t, "update_knowledge", err)
	if err != nil || res == nil || res.IsError {
		t.Fatalf("title-only update was rejected because the stored resource is a ghost: %v %s", err, toolText(res))
	}
	stored := w.knowledge.mustGet(mcpSpace, "k-ghost")
	if stored.Resource != "ghost-res" || stored.Title != "renamed ghost" || w.plaintext(stored.Content) != "ghost body" {
		t.Fatalf("title-only update changed the ghost binding or body: resource %q title %q", stored.Resource, stored.Title)
	}
}

func TestMCPKnowledgeBind_ExplicitGhostResourceRejected(t *testing.T) {
	w := newMCPWorld(t, true)
	w.seedKnowledge("viewer", mcpSpace, "k-ghost", "ghost body", "ghost-res")
	session := w.session(t, "token-viewer", mcpSpace)
	res, err := callTool(t, session, "update_knowledge", map[string]any{
		"id": "k-ghost", "resource": "ghost-res",
	})
	requireTool(t, "update_knowledge", err)
	if err == nil && (res == nil || !res.IsError) {
		t.Fatal("update explicitly wrote a ghost resource id; that write must be rejected")
	}
	if !clearClientRejection(res, err) {
		t.Fatalf("error = %s", toolBlob(res, err))
	}
	stored := w.knowledge.mustGet(mcpSpace, "k-ghost")
	if stored.Resource != "ghost-res" || w.plaintext(stored.Content) != "ghost body" {
		t.Fatal("rejected ghost write changed the row")
	}
}

func TestMCPKnowledgeBind_SpaceArgumentCannotSpoof(t *testing.T) {
	w := newMCPWorld(t, true)
	w.resources.put(types.Resource{ID: "diary", SpaceID: mcpSpace, Title: "Diary", Tag: "resources"})
	w.resources.put(types.Resource{ID: "diary", SpaceID: mcpOtherSpace, Title: "Diary", Tag: "resources"})
	session := w.session(t, "token-editor", mcpSpace)
	before := w.knowledge.ids()
	res, err := callTool(t, session, "create_knowledge", map[string]any{
		"content": "stay in auth space", "resource": "diary",
		"space_id": mcpOtherSpace, "spaceId": mcpOtherSpace,
	})
	if created := createdInSpace(w, mcpOtherSpace, before); len(created) != 0 {
		t.Fatal("create_knowledge wrote the space named by the tool argument")
	}
	if err == nil && res != nil && !res.IsError {
		id := stringField(t, structuredMap(t, res), "id")
		got := w.knowledge.mustGet(mcpSpace, id)
		if got.SpaceID != mcpSpace || got.Resource != "diary" {
			t.Fatalf("created space=%s resource=%s, want the auth space and diary", got.SpaceID, got.Resource)
		}
	}
}

func createdInSpace(w *mcpWorld, spaceID string, before map[string]struct{}) []*types.Knowledge {
	var out []*types.Knowledge
	for _, row := range w.knowledge.createdSince(before) {
		if row.SpaceID == spaceID {
			out = append(out, row)
		}
	}
	return out
}
