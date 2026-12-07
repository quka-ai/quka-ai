package tools_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/quka-ai/quka-ai/app/core/srv"
	"github.com/quka-ai/quka-ai/pkg/types"
)

// Contract tests for the approved MCP memory-edit behavior.
// update_knowledge, the tightened create permission, the 500_000 byte cap,
// and header-only access tokens are not implemented, so those cases fail.
// Assertions describe observable behavior. Do not weaken them, and do not
// treat a get_knowledge blocks preview (at most 6 segments) as an update body.
// /image query-token auth is out of scope and is not exercised here.

func TestMCPUpdateKnowledge_Registered(t *testing.T) {
	w := newMCPWorld(t, true)
	session := w.session(t, "token-chief", mcpSpace)
	listed, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	names := map[string]bool{}
	for _, tool := range listed.Tools {
		names[tool.Name] = true
	}
	for _, name := range []string{"create_knowledge", "get_knowledge", "search_knowledges"} {
		if !names[name] {
			t.Fatalf("regression: %s missing from tools/list", name)
		}
	}
	if !names["update_knowledge"] {
		t.Fatal("update_knowledge is not registered")
	}
}

func TestMCPUpdateKnowledge_IDRequired(t *testing.T) {
	w := newMCPWorld(t, true)
	session := w.session(t, "token-viewer", mcpSpace)
	before := w.knowledge.mustGet(mcpSpace, "k-viewer")
	res, err := callTool(t, session, "update_knowledge", map[string]any{"title": "no id"})
	requireTool(t, "update_knowledge", err)
	if err == nil && (res == nil || !res.IsError) {
		t.Fatal("update_knowledge without id succeeded")
	}
	got := w.knowledge.mustGet(mcpSpace, "k-viewer")
	if got.Title != before.Title || w.plaintext(got.Content) != "body-of-viewer" {
		t.Fatal("update without id modified the knowledge")
	}
}

func TestMCPUpdateKnowledge_RequiresAtLeastOneField(t *testing.T) {
	w := newMCPWorld(t, true)
	session := w.session(t, "token-viewer", mcpSpace)
	res, err := callTool(t, session, "update_knowledge", map[string]any{"id": "k-viewer"})
	requireTool(t, "update_knowledge", err)
	if err == nil && (res == nil || !res.IsError) {
		t.Fatal("update_knowledge with only id succeeded; at least one of content, title, tags, resource is required")
	}
	got := w.knowledge.mustGet(mcpSpace, "k-viewer")
	if w.plaintext(got.Content) != "body-of-viewer" || got.Title != "title-k-viewer" {
		t.Fatal("empty update modified the knowledge")
	}
}

func TestMCPUpdateKnowledge_ContentReplacementAndGet(t *testing.T) {
	// Full markdown replacement. Do not round-trip a get_knowledge blocks
	// preview (at most 6 segments) and write that preview back.
	var lines []string
	for i := 0; i < 20; i++ {
		lines = append(lines, "line full markdown replacement "+string(rune('a'+i)))
	}
	body := strings.Join(lines, "\n")

	w := newMCPWorld(t, true)
	session := w.session(t, "token-viewer", mcpSpace)
	res, err := callTool(t, session, "update_knowledge", map[string]any{
		"id":      "k-viewer",
		"content": body,
	})
	requireTool(t, "update_knowledge", err)
	if err != nil || res == nil || res.IsError {
		t.Fatalf("author content update failed: %v %s", err, toolText(res))
	}
	payload := structuredMap(t, res)
	if stringField(t, payload, "id") != "k-viewer" {
		t.Fatalf("id = %#v", payload["id"])
	}
	if stringField(t, payload, "status") != "updated_and_reprocessing" {
		t.Fatalf("status = %#v, want updated_and_reprocessing", payload["status"])
	}
	fields := updatedFields(t, payload)
	if !containsField(fields, "content") {
		t.Fatalf("updated_fields = %#v, want content", fields)
	}
	if _, echoed := payload["content"]; echoed || strings.Contains(toolBlob(res, nil), body) {
		t.Fatal("update response echoed the full content; callers must get_knowledge for the body")
	}
	stored := w.knowledge.mustGet(mcpSpace, "k-viewer")
	if w.plaintext(stored.Content) != body {
		t.Fatalf("stored plaintext length %d, want full replacement length %d", len(w.plaintext(stored.Content)), len(body))
	}
	if stored.Stage != types.KNOWLEDGE_STAGE_SUMMARIZE {
		t.Fatalf("content update left stage at %s, want Summarize", stored.Stage)
	}

	got, err := callTool(t, session, "get_knowledge", map[string]any{"id": "k-viewer"})
	if err != nil || got == nil || got.IsError {
		t.Fatalf("get after update: %v %s", err, toolText(got))
	}
	view := structuredMap(t, got)
	if stringField(t, view, "content") != body {
		t.Fatalf("get content length %d, want %d", len(stringField(t, view, "content")), len(body))
	}
}

func TestMCPUpdateKnowledge_TitleOnlyDoesNotClearBody(t *testing.T) {
	for _, content := range []any{nil, ""} {
		name := "omitted"
		args := map[string]any{"id": "k-viewer", "title": "renamed"}
		if content != nil {
			name = "empty_string"
			args["content"] = content
		}
		t.Run(name, func(t *testing.T) {
			w := newMCPWorld(t, true)
			session := w.session(t, "token-viewer", mcpSpace)
			writes := w.vectors.Writes()
			res, err := callTool(t, session, "update_knowledge", args)
			requireTool(t, "update_knowledge", err)
			if err != nil || res == nil || res.IsError {
				t.Fatalf("title-only update failed: %v %s", err, toolText(res))
			}
			payload := structuredMap(t, res)
			if stringField(t, payload, "status") != "updated" {
				t.Fatalf("status = %#v, want updated when content is omitted", payload["status"])
			}
			fields := updatedFields(t, payload)
			if !containsField(fields, "title") || containsField(fields, "content") {
				t.Fatalf("updated_fields = %#v, want title and not content", fields)
			}
			if strings.Contains(toolBlob(res, nil), "body-of-viewer") {
				t.Fatal("title-only update echoed the stored body")
			}
			got := w.knowledge.mustGet(mcpSpace, "k-viewer")
			if w.plaintext(got.Content) != "body-of-viewer" {
				t.Fatalf("title-only update cleared the body: plaintext length %d", len(w.plaintext(got.Content)))
			}
			if got.Title != "renamed" {
				t.Fatalf("title = %q, want renamed", got.Title)
			}
			if got.Stage != types.KNOWLEDGE_STAGE_DONE {
				t.Fatalf("title-only update moved stage to %s; summarization/vectorization must not re-run", got.Stage)
			}
			if w.vectors.Writes() != writes {
				t.Fatalf("title-only update wrote vectors (%d -> %d)", writes, w.vectors.Writes())
			}
		})
	}
}

func TestMCPUpdateKnowledge_TagsAndResourceDoNotClearBody(t *testing.T) {
	w := newMCPWorld(t, true)
	session := w.session(t, "token-viewer", mcpSpace)

	t.Run("tags", func(t *testing.T) {
		res, err := callTool(t, session, "update_knowledge", map[string]any{
			"id":   "k-viewer",
			"tags": []string{"alpha", "beta"},
		})
		requireTool(t, "update_knowledge", err)
		if err != nil || res == nil || res.IsError {
			t.Fatalf("tags update failed: %v %s", err, toolText(res))
		}
		got := w.knowledge.mustGet(mcpSpace, "k-viewer")
		if w.plaintext(got.Content) != "body-of-viewer" {
			t.Fatal("tags-only update cleared the body")
		}
		if got.Stage != types.KNOWLEDGE_STAGE_DONE {
			t.Fatalf("tags-only update moved stage to %s", got.Stage)
		}
	})

	t.Run("resource", func(t *testing.T) {
		res, err := callTool(t, session, "update_knowledge", map[string]any{
			"id":       "k-viewer",
			"resource": "notes",
		})
		requireTool(t, "update_knowledge", err)
		if err != nil || res == nil || res.IsError {
			t.Fatalf("resource update failed: %v %s", err, toolText(res))
		}
		got := w.knowledge.mustGet(mcpSpace, "k-viewer")
		if w.plaintext(got.Content) != "body-of-viewer" {
			t.Fatal("resource-only update cleared the body")
		}
		if got.Resource != "notes" {
			t.Fatalf("resource = %q, want notes", got.Resource)
		}
		if got.Stage != types.KNOWLEDGE_STAGE_DONE {
			t.Fatalf("resource-only update moved stage to %s", got.Stage)
		}
	})
}

func TestMCPUpdateKnowledge_ResourceMemoryForbidden(t *testing.T) {
	w := newMCPWorld(t, true)
	session := w.session(t, "token-viewer", mcpSpace)
	res, err := callTool(t, session, "update_knowledge", map[string]any{
		"id":       "k-viewer",
		"resource": types.MEMORY_BACKING_RESOURCE,
	})
	requireTool(t, "update_knowledge", err)
	if err == nil && (res == nil || !res.IsError) {
		t.Fatal("update_knowledge accepted resource __memory__")
	}
	if strings.Contains(toolBlob(res, err), "body-of-viewer") {
		t.Fatal("rejected __memory__ update echoed the body")
	}
	got := w.knowledge.mustGet(mcpSpace, "k-viewer")
	if got.Resource == types.MEMORY_BACKING_RESOURCE || w.plaintext(got.Content) != "body-of-viewer" {
		t.Fatal("forbidden resource update changed the knowledge")
	}
}

func TestMCPUpdateKnowledge_MemoryBackingDoesNotLeak(t *testing.T) {
	const secret = "SECRET_MEMORY_BACKING_DO_NOT_LEAK"
	w := newMCPWorld(t, true)
	session := w.session(t, "token-viewer", mcpSpace)

	got, err := callTool(t, session, "get_knowledge", map[string]any{"id": "k-memory"})
	if err == nil && got != nil && !got.IsError {
		t.Fatal("get_knowledge returned __memory__ backing knowledge")
	}
	if strings.Contains(toolBlob(got, err), secret) {
		t.Fatal("get_knowledge leaked __memory__ backing content")
	}

	res, err := callTool(t, session, "update_knowledge", map[string]any{
		"id":    "k-memory",
		"title": "renamed",
	})
	requireTool(t, "update_knowledge", err)
	if err == nil && (res == nil || !res.IsError) {
		t.Fatal("update_knowledge modified __memory__ backing knowledge")
	}
	if strings.Contains(toolBlob(res, err), secret) {
		t.Fatal("update_knowledge leaked __memory__ backing content")
	}
	stored := w.knowledge.mustGet(mcpSpace, "k-memory")
	if w.plaintext(stored.Content) != secret || stored.Title != "title-k-memory" {
		t.Fatal("__memory__ backing knowledge was modified")
	}
}

func TestMCPUpdateKnowledge_DoesNotChangeUserID(t *testing.T) {
	w := newMCPWorld(t, true)
	session := w.session(t, "token-viewer", mcpSpace)
	res, err := callTool(t, session, "update_knowledge", map[string]any{
		"id":      "k-viewer",
		"title":   "renamed",
		"user_id": "chief",
	})
	requireTool(t, "update_knowledge", err)
	stored := w.knowledge.mustGet(mcpSpace, "k-viewer")
	if stored.UserID != "viewer" {
		t.Fatalf("user_id = %s, want viewer; ownership must not be writable", stored.UserID)
	}
	if err == nil && res != nil && !res.IsError && w.plaintext(stored.Content) != "body-of-viewer" {
		t.Fatal("user_id update cleared the body")
	}
}

func TestMCPUpdateKnowledge_RoleMatrix(t *testing.T) {
	// MCP update is author-only. HTTP PUT stays PermissionEdit and is not
	// asserted here; an editor must still be denied when editing someone else.
	type row struct {
		name  string
		token string
		id    string
		allow bool
	}
	rows := []row{
		{"chief_own", "token-chief", "k-chief", true},
		{"chief_other", "token-chief", "k-viewer", false},
		{"admin_own", "token-admin", "k-admin", true},
		{"admin_other", "token-admin", "k-viewer", false},
		{"editor_own", "token-editor", "k-editor", true},
		{"editor_other", "token-editor", "k-viewer", false},
		{"viewer_own", "token-viewer", "k-viewer", true},
		{"viewer_other", "token-viewer", "k-editor", false},
		{"member_own", "token-member", "k-member", true},
		{"member_other", "token-member", "k-viewer", false},
	}
	w := newMCPWorld(t, true)
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			before := w.knowledge.mustGet(mcpSpace, tc.id)
			session := w.session(t, tc.token, mcpSpace)
			res, err := callTool(t, session, "update_knowledge", map[string]any{
				"id":    tc.id,
				"title": "matrix-" + tc.name,
			})
			requireTool(t, "update_knowledge", err)
			got := w.knowledge.mustGet(mcpSpace, tc.id)
			if w.plaintext(got.Content) != w.plaintext(before.Content) {
				t.Fatalf("role matrix update cleared the body for %s", tc.name)
			}
			if tc.allow {
				if err != nil || res == nil || res.IsError {
					t.Fatalf("author update denied for %s: %v %s", tc.name, err, toolText(res))
				}
				if got.Title != "matrix-"+tc.name {
					t.Fatalf("title = %q, want matrix title", got.Title)
				}
				if got.UserID != before.UserID {
					t.Fatalf("user_id changed from %s to %s", before.UserID, got.UserID)
				}
				return
			}
			if err == nil && res != nil && !res.IsError {
				t.Fatalf("%s updated another author's knowledge; MCP update is author-only and does not follow HTTP PermissionEdit", tc.name)
			}
			if got.Title != before.Title {
				t.Fatalf("denied update changed title to %q", got.Title)
			}
		})
	}

	t.Run("non_member", func(t *testing.T) {
		before := w.knowledge.mustGet(mcpSpace, "k-viewer")
		_, err := w.dial(t, "Bearer token-outsider", mcpSpace, "")
		if err == nil || !strings.Contains(err.Error(), "401") {
			t.Fatalf("non-member connect error = %v, want HTTP 401", err)
		}
		got := w.knowledge.mustGet(mcpSpace, "k-viewer")
		if got.Title != before.Title {
			t.Fatalf("non-member changed title from %q to %q", before.Title, got.Title)
		}
	})
}

func TestMCPUpdateKnowledge_WrongSpaceDenied(t *testing.T) {
	w := newMCPWorld(t, true)
	session := w.session(t, "token-editor", mcpOtherSpace)
	res, err := callTool(t, session, "update_knowledge", map[string]any{
		"id":    "k-editor",
		"title": "moved",
	})
	requireTool(t, "update_knowledge", err)
	if err == nil && res != nil && !res.IsError {
		t.Fatal("update in another space succeeded")
	}
	if strings.Contains(toolBlob(res, err), "body-of-editor") {
		t.Fatal("wrong-space update leaked the body")
	}
	got := w.knowledge.mustGet(mcpSpace, "k-editor")
	if got.Title != "title-k-editor" || w.plaintext(got.Content) != "body-of-editor" {
		t.Fatal("wrong-space update modified the knowledge in its real space")
	}
}

func TestMCPUpdateKnowledge_ContentByteLimit(t *testing.T) {
	w := newMCPWorld(t, true)
	session := w.session(t, "token-editor", mcpSpace)

	t.Run("exactly_500000_accepted", func(t *testing.T) {
		body := strings.Repeat("b", mcpContentByteLimit)
		assertUpdateContent(t, w, session, "k-editor", body, false)
	})
	t.Run("one_over_500000_rejected_even_under_512000", func(t *testing.T) {
		body := strings.Repeat("c", mcpContentByteLimit+1)
		if len(body) >= 512000 {
			t.Fatalf("fixture len %d is not under 512000; the test would not catch a 512000 cap", len(body))
		}
		assertUpdateContent(t, w, session, "k-editor", body, true)
	})
	t.Run("rune_count_500000_rejected", func(t *testing.T) {
		body := strings.Repeat("中", mcpContentByteLimit)
		if len([]rune(body)) != mcpContentByteLimit || len(body) <= mcpContentByteLimit {
			t.Fatalf("fixture runes=%d bytes=%d", len([]rune(body)), len(body))
		}
		assertUpdateContent(t, w, session, "k-editor", body, true)
	})
	t.Run("multibyte_under_limit_accepted", func(t *testing.T) {
		body := strings.Repeat("中", 166666) // 499998 bytes
		if len(body) >= mcpContentByteLimit {
			t.Fatalf("fixture bytes %d", len(body))
		}
		assertUpdateContent(t, w, session, "k-editor", body, false)
	})
	t.Run("huge_title_not_counted", func(t *testing.T) {
		res, err := callTool(t, session, "update_knowledge", map[string]any{
			"id":    "k-editor",
			"title": strings.Repeat("t", 200_000),
		})
		requireTool(t, "update_knowledge", err)
		if err != nil || res == nil || res.IsError {
			t.Fatalf("huge title was rejected; title does not count toward %d content bytes: %v %s", mcpContentByteLimit, err, toolText(res))
		}
		got := w.knowledge.mustGet(mcpSpace, "k-editor")
		if w.plaintext(got.Content) == "" {
			t.Fatal("huge title update cleared the body")
		}
	})
	t.Run("data_uri_counts", func(t *testing.T) {
		prefix := "data:image/png;base64,"
		body := prefix + strings.Repeat("A", mcpContentByteLimit+1-len(prefix))
		if len(body) != mcpContentByteLimit+1 || !strings.Contains(body, "data:image/png;base64,") {
			t.Fatalf("data uri fixture bytes=%d", len(body))
		}
		assertUpdateContent(t, w, session, "k-editor", body, true)
	})
}

func TestMCPCreateKnowledge_RequiresPermissionEdit(t *testing.T) {
	w := newMCPWorld(t, true)
	allowed := []struct{ role, token string }{
		{srv.RoleChief, "token-chief"},
		{srv.RoleAdmin, "token-admin"},
		{srv.RoleEditor, "token-editor"},
	}
	for _, tc := range allowed {
		t.Run(tc.role+"_can_create", func(t *testing.T) {
			session := w.session(t, tc.token, mcpSpace)
			id := createKnowledge(t, w, session, "created by "+tc.role)
			stored := w.knowledge.mustGet(mcpSpace, id)
			if stored.UserID != userIDForToken(tc.token) {
				t.Fatalf("created user_id = %s, want %s", stored.UserID, userIDForToken(tc.token))
			}
			if w.plaintext(stored.Content) != "created by "+tc.role {
				t.Fatalf("created plaintext = %q", w.plaintext(stored.Content))
			}
		})
	}

	denied := []struct{ role, token string }{
		{srv.RoleViewer, "token-viewer"},
		{srv.RoleMember, "token-member"},
	}
	for _, tc := range denied {
		t.Run(tc.role+"_cannot_create", func(t *testing.T) {
			before := w.knowledge.ids()
			session := w.session(t, tc.token, mcpSpace)
			res, err := callTool(t, session, "create_knowledge", map[string]any{
				"content": "viewer must not create",
			})
			if err != nil {
				t.Fatalf("create_knowledge transport error: %v", err)
			}
			if !res.IsError || !permissionDenied(res, nil) {
				t.Fatalf("%s create_knowledge succeeded; PermissionEdit is required. result=%s", tc.role, toolText(res))
			}
			if created := w.knowledge.createdSince(before); len(created) != 0 {
				t.Fatalf("%s create was denied but stored %d rows", tc.role, len(created))
			}
		})
	}

	t.Run("non_member_cannot_create", func(t *testing.T) {
		_, err := w.dial(t, "Bearer token-outsider", mcpSpace, "")
		if err == nil || !strings.Contains(err.Error(), "401") {
			t.Fatalf("non-member connect error = %v, want HTTP 401", err)
		}
	})
}

func TestMCPCreateKnowledge_ContentByteLimit(t *testing.T) {
	w := newMCPWorld(t, true)
	session := w.session(t, "token-editor", mcpSpace)

	t.Run("small_content_still_created", func(t *testing.T) {
		id := createKnowledge(t, w, session, "small")
		if w.plaintext(w.knowledge.mustGet(mcpSpace, id).Content) != "small" {
			t.Fatal("small create did not round-trip")
		}
	})
	t.Run("exactly_500000_accepted", func(t *testing.T) {
		body := strings.Repeat("a", mcpContentByteLimit)
		id := createKnowledge(t, w, session, body)
		if got := w.plaintext(w.knowledge.mustGet(mcpSpace, id).Content); got != body {
			t.Fatalf("stored plaintext bytes %d, want %d; do not measure ciphertext or truncate", len(got), len(body))
		}
	})
	t.Run("one_over_500000_rejected_even_under_512000", func(t *testing.T) {
		body := strings.Repeat("a", mcpContentByteLimit+1)
		assertCreateRejected(t, w, session, body)
	})
	t.Run("rune_count_500000_rejected", func(t *testing.T) {
		body := strings.Repeat("中", mcpContentByteLimit)
		if len(body) <= mcpContentByteLimit {
			t.Fatalf("fixture bytes %d", len(body))
		}
		assertCreateRejected(t, w, session, body)
	})
	t.Run("multibyte_under_limit_accepted", func(t *testing.T) {
		body := strings.Repeat("中", 166666)
		if len(body) != 499998 {
			t.Fatalf("fixture bytes %d, want 499998", len(body))
		}
		id := createKnowledge(t, w, session, body)
		if got := len(w.plaintext(w.knowledge.mustGet(mcpSpace, id).Content)); got != len(body) {
			t.Fatalf("stored bytes %d, want %d", got, len(body))
		}
	})
	t.Run("huge_title_and_tags_not_counted", func(t *testing.T) {
		body := strings.Repeat("q", mcpContentByteLimit)
		before := w.knowledge.ids()
		res, err := callTool(t, session, "create_knowledge", map[string]any{
			"content":  body,
			"title":    strings.Repeat("T", 100_000),
			"tags":     []string{strings.Repeat("g", 100_000)},
			"resource": "notes",
		})
		if err != nil || res == nil || res.IsError {
			t.Fatalf("title/tags/resource were counted toward the content limit: %v %s", err, toolText(res))
		}
		created := w.knowledge.createdSince(before)
		if len(created) != 1 {
			t.Fatalf("created %d rows", len(created))
		}
		if w.plaintext(created[0].Content) != body {
			t.Fatal("accepted create did not store the full plaintext")
		}
	})
	t.Run("data_uri_counts", func(t *testing.T) {
		prefix := "note data:application/octet-stream;base64,"
		body := prefix + strings.Repeat("B", mcpContentByteLimit+1-len(prefix))
		if !strings.HasPrefix(body, prefix) || len(body) != mcpContentByteLimit+1 {
			t.Fatalf("data uri fixture bytes=%d", len(body))
		}
		assertCreateRejected(t, w, session, body)
	})
	t.Run("remote_url_text_accepted_without_fetch", func(t *testing.T) {
		// The URL string counts as text. The object it names must not be fetched
		// or added via file_size. 192.0.2.1 is documentation range and will hang
		// if the handler downloads it.
		body := "see ![diagram](http://192.0.2.1/huge.bin) end"
		id := createKnowledge(t, w, session, body)
		if w.plaintext(w.knowledge.mustGet(mcpSpace, id).Content) != body {
			t.Fatal("short remote image URL was rewritten or rejected")
		}
	})
}

func TestMCPAccessToken_HeaderOnly(t *testing.T) {
	// Query access tokens are removed for MCP only. /image FlexibleAuth is
	// unchanged and is intentionally not covered.
	w := newMCPWorld(t, false)
	const initBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`

	t.Run("query_token_only_is_401", func(t *testing.T) {
		rec := postMCP(t, w.baseURL+"/api/v1/mcp?token=token-chief&space_id="+mcpSpace, "", initBody, "")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("valid ?token= was accepted with HTTP %d; MCP access tokens must come from Authorization and this request must be 401. body: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("authorization_bearer_still_works", func(t *testing.T) {
		rec := postMCP(t, w.baseURL+"/api/v1/mcp", "Bearer token-chief", initBody, mcpSpace)
		if rec.Code == http.StatusUnauthorized {
			t.Fatalf("Authorization Bearer was rejected: %s", rec.Body.String())
		}
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "quka-ai-mcp") {
			t.Fatalf("Authorization Bearer initialize: HTTP %d body %s", rec.Code, rec.Body.String())
		}
		session := w.session(t, "token-chief", mcpSpace)
		got, err := callTool(t, session, "get_knowledge", map[string]any{"id": "k-chief"})
		if err != nil || got == nil || got.IsError {
			t.Fatalf("header session get_knowledge: %v %s", err, toolText(got))
		}
		if stringField(t, structuredMap(t, got), "content") != "body-of-chief" {
			t.Fatal("header session did not read the caller's knowledge")
		}
	})

	t.Run("raw_authorization_token_still_works", func(t *testing.T) {
		user, err := validateMCP(w, "/api/v1/mcp", map[string]string{
			"Authorization": "token-editor",
			"X-Space-ID":    mcpSpace,
		})
		if err != nil {
			t.Fatalf("raw Authorization token rejected: %v", err)
		}
		if user.UserID != "editor" {
			t.Fatalf("user = %s, want editor", user.UserID)
		}
	})

	t.Run("garbage_query_token_does_not_override_header", func(t *testing.T) {
		user, err := validateMCP(w, "/api/v1/mcp?token=not-a-real-token&space_id="+mcpSpace, map[string]string{
			"Authorization": "Bearer token-viewer",
			"X-Space-ID":    mcpSpace,
		})
		if err != nil {
			t.Fatalf("Authorization was rejected because ?token= is still read: %v", err)
		}
		if user.UserID != "viewer" {
			t.Fatalf("user = %s, want viewer from the Authorization header", user.UserID)
		}
	})

	t.Run("other_users_query_token_does_not_win", func(t *testing.T) {
		user, err := validateMCP(w, "/api/v1/mcp?token=token-chief", map[string]string{
			"Authorization": "Bearer token-viewer",
			"X-Space-ID":    mcpSpace,
		})
		if err != nil {
			t.Fatalf("header token rejected: %v", err)
		}
		if user.UserID != "viewer" {
			t.Fatalf("user = %s, want viewer; ?token= must not select the user", user.UserID)
		}
	})

	t.Run("query_space_id_still_allowed", func(t *testing.T) {
		user, err := validateMCP(w, "/api/v1/mcp?space_id="+mcpSpace, map[string]string{
			"Authorization": "Bearer token-admin",
		})
		if err != nil {
			t.Fatalf("header token with query space_id rejected: %v", err)
		}
		if user.UserID != "admin" || user.SpaceID != mcpSpace {
			t.Fatalf("user=%s space=%s", user.UserID, user.SpaceID)
		}
	})

	t.Run("missing_token", func(t *testing.T) {
		if _, err := validateMCP(w, "/api/v1/mcp", map[string]string{"X-Space-ID": mcpSpace}); err == nil {
			t.Fatal("missing access token was accepted")
		}
	})

	t.Run("missing_space", func(t *testing.T) {
		if _, err := validateMCP(w, "/api/v1/mcp", map[string]string{"Authorization": "Bearer token-chief"}); err == nil {
			t.Fatal("missing space was accepted")
		}
	})

	t.Run("resource_defaults_and_header_optional", func(t *testing.T) {
		user, err := validateMCP(w, "/api/v1/mcp", map[string]string{
			"Authorization": "Bearer token-chief",
			"X-Space-ID":    mcpSpace,
		})
		if err != nil {
			t.Fatal(err)
		}
		if user.Resource != types.DEFAULT_RESOURCE {
			t.Fatalf("default resource = %q, want %s", user.Resource, types.DEFAULT_RESOURCE)
		}
		user, err = validateMCP(w, "/api/v1/mcp", map[string]string{
			"Authorization": "Bearer token-chief",
			"X-Space-ID":    mcpSpace,
			"X-Resource":    "notes",
		})
		if err != nil {
			t.Fatal(err)
		}
		if user.Resource != "notes" {
			t.Fatalf("X-Resource = %q, want notes", user.Resource)
		}
	})

	t.Run("query_resource_still_allowed", func(t *testing.T) {
		user, err := validateMCP(w, "/api/v1/mcp?resource=notes", map[string]string{
			"Authorization": "Bearer token-chief",
			"X-Space-ID":    mcpSpace,
		})
		if err != nil {
			t.Fatal(err)
		}
		if user.Resource != "notes" {
			t.Fatalf("query resource = %q, want notes", user.Resource)
		}
	})

	t.Run("expired_token_rejected", func(t *testing.T) {
		if _, err := validateMCP(w, "/api/v1/mcp", map[string]string{
			"Authorization": "Bearer token-expired",
			"X-Space-ID":    mcpSpace,
		}); err == nil {
			t.Fatal("expired token was accepted")
		}
	})

	t.Run("non_member_rejected", func(t *testing.T) {
		_, err := validateMCP(w, "/api/v1/mcp", map[string]string{
			"Authorization": "Bearer token-outsider",
			"X-Space-ID":    mcpSpace,
		})
		if err == nil || !strings.Contains(err.Error(), "access") {
			t.Fatalf("non-member error = %v", err)
		}
	})
}

func TestMCPGetAndSearch_AccessUnchanged(t *testing.T) {
	w := newMCPWorld(t, true)

	t.Run("viewer_can_get_another_authors_knowledge", func(t *testing.T) {
		session := w.session(t, "token-viewer", mcpSpace)
		res, err := callTool(t, session, "get_knowledge", map[string]any{"id": "k-editor"})
		if err != nil || res == nil || res.IsError {
			t.Fatalf("viewer get was denied; this work must not add an author or PermissionEdit gate to get: %v %s", err, toolText(res))
		}
		if stringField(t, structuredMap(t, res), "content") != "body-of-editor" {
			t.Fatal("viewer get returned unexpected content")
		}
	})

	t.Run("member_can_get", func(t *testing.T) {
		session := w.session(t, "token-member", mcpSpace)
		res, err := callTool(t, session, "get_knowledge", map[string]any{"id": "k-chief"})
		if err != nil || res == nil || res.IsError {
			t.Fatalf("member get was denied: %v %s", err, toolText(res))
		}
	})

	t.Run("non_member_cannot_get_or_search", func(t *testing.T) {
		_, err := w.dial(t, "Bearer token-outsider", mcpSpace, "")
		if err == nil || !strings.Contains(err.Error(), "401") {
			t.Fatalf("non-member connect error = %v, want HTTP 401", err)
		}
	})

	t.Run("viewer_search_is_not_forbidden", func(t *testing.T) {
		// Empty query stops in the existing handler before retrieval. A viewer
		// must reach that check. Do not send a real query: retrieval embeds
		// through the model gateway and is outside this access gate.
		session := w.session(t, "token-viewer", mcpSpace)
		res, err := callTool(t, session, "search_knowledges", map[string]any{"query": ""})
		msg := strings.ToLower(toolBlob(res, err))
		if strings.Contains(msg, "permission") || strings.Contains(msg, "does not have access") || strings.Contains(msg, "401") {
			t.Fatalf("viewer search hit an access gate this work must not add: %s", msg)
		}
		if err == nil && res != nil && !res.IsError {
			t.Fatal("empty search query succeeded; existing validation should reject it")
		}
		if !strings.Contains(msg, "query") && !strings.Contains(msg, "required") && !strings.Contains(msg, "invalid") {
			t.Fatalf("viewer search did not reach the tool: %s", msg)
		}
	})

	t.Run("wrong_space_get_does_not_leak", func(t *testing.T) {
		session := w.session(t, "token-viewer", mcpOtherSpace)
		res, err := callTool(t, session, "get_knowledge", map[string]any{"id": "k-editor"})
		if err == nil && res != nil && !res.IsError {
			t.Fatal("get in another space returned the knowledge")
		}
		if strings.Contains(toolBlob(res, err), "body-of-editor") {
			t.Fatal("wrong-space get leaked the body")
		}
	})
}
