package tools_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/redis/go-redis/v9"

	"github.com/quka-ai/quka-ai/app/core/srv"
	"github.com/quka-ai/quka-ai/pkg/ai"
	"github.com/quka-ai/quka-ai/pkg/mark"
	"github.com/quka-ai/quka-ai/pkg/types"
)

// Failing TDD contracts for MCP outbound $hidden redaction.
// Production behavior is not implemented. These tests lock the approved
// develop-only contract: get_knowledge and search_knowledges replace
// $hidden[plaintext] with $hidden[ref:<opaque>], keep the mapping only on the
// server, and store that mapping with EncryptData. request_sensitive_reveal
// decides the URL. In-site ChatLogic / mark.Do stays on its own path.
// Do not weaken assertions to match today's plaintext MCP reads.

const (
	redactionSecret     = "plaintext-secret-13800138000"
	redactionSecretAlt  = "plaintext-secret-13900139000"
	redactionToolName   = "request_sensitive_reveal"
	redactionMappingTTL = 24 * time.Hour
	redactionRefLimit   = 64
	redactionFinalLimit = 100_000
)

var hiddenRefPattern = regexp.MustCompile(`\$hidden\[ref:([^]]+)\]`)

func TestOutboundRedaction_ReplacesPlaintextKeepsRefAndEllipsis(t *testing.T) {
	// Plan §9.1. Already-ref and ellipsis forms are not rewritten.
	const authored = "电话 $hidden[" + redactionSecret + "] 与 $hidden[ref:tok_old] 与 $hidden[...]"
	w, mr := newRedactionWorld(t)
	logs := captureLogs(t)
	session := w.session(t, "token-viewer", mcpSpace)
	w.seedKnowledge("viewer", mcpSpace, "k-hidden-mix", authored, types.DEFAULT_RESOURCE)

	res := mustCallOK(t, session, "get_knowledge", map[string]any{"id": "k-hidden-mix"})
	blob := toolBlob(res, nil)
	payload := structuredMap(t, res)
	content := stringField(t, payload, "content")
	if leakedSecret(blob, redactionSecret) || leakedSecret(content, redactionSecret) {
		t.Fatalf("MCP get returned the author plaintext inside $hidden; outbound reads must replace it with $hidden[ref:<opaque>]. body: %s", blob)
	}
	if strings.Count(content, "$hidden[ref:tok_old]") != 1 {
		t.Fatalf("content rewrote an existing ref marker: %s", content)
	}
	if strings.Count(content, "$hidden[...]") != 1 {
		t.Fatalf("content rewrote the ellipsis marker: %s", content)
	}
	refs := newRefs(content)
	if len(refs) != 1 {
		t.Fatalf("new refs in content = %#v, want exactly one $hidden[ref:<opaque>] besides tok_old", refs)
	}
	if !strings.Contains(blob, "$hidden[ref:"+refs[0]+"]") {
		t.Fatalf("TextContent and structured content diverged; both must carry the ref form. body: %s", blob)
	}
	sessionID := stringField(t, payload, "redaction_session_id")
	if !boolField(t, payload, "redaction_occurred") {
		t.Fatal("redaction_occurred = false after a plaintext marker was replaced")
	}
	if numberField(t, payload, "redaction_count") != 1 {
		t.Fatalf("redaction_count = %d, want 1", numberField(t, payload, "redaction_count"))
	}
	assertEncryptDataMapping(t, w, mr, sessionID, redactionSecret)
	if strings.Contains(logs.String(), redactionSecret) {
		t.Fatal("logs contain the hidden plaintext")
	}
}

func TestOutboundRedaction_IdenticalPlaintextSharesOneRef(t *testing.T) {
	authored := "a $hidden[" + redactionSecret + "] b $hidden[" + redactionSecret + "] c $hidden[" + redactionSecretAlt + "]"
	w, _ := newRedactionWorld(t)
	session := w.session(t, "token-viewer", mcpSpace)
	w.seedKnowledge("viewer", mcpSpace, "k-hidden-dup", authored, types.DEFAULT_RESOURCE)

	res := mustCallOK(t, session, "get_knowledge", map[string]any{"id": "k-hidden-dup"})
	content := stringField(t, structuredMap(t, res), "content")
	if leakedSecret(content, redactionSecret) || leakedSecret(content, redactionSecretAlt) {
		t.Fatalf("duplicate markers were not redacted: %s", content)
	}
	refs := newRefs(content)
	if len(refs) != 2 {
		t.Fatalf("distinct new refs = %#v, want 2 (one shared by the repeated plaintext, one for the other plaintext)", refs)
	}
	var shared, other int
	for _, ref := range hiddenRefPattern.FindAllStringSubmatch(content, -1) {
		if ref[1] == "tok_old" {
			continue
		}
		switch strings.Count(content, "$hidden[ref:"+ref[1]+"]") {
		case 2:
			shared++
		case 1:
			other++
		default:
			t.Fatalf("ref %s occurred an unexpected number of times in %s", ref[1], content)
		}
	}
	if shared != 2 || other != 1 {
		t.Fatalf("repeated plaintext must map to one ref used twice; content: %s", content)
	}
}

func TestMCPGetKnowledge_NoHiddenMarkerStaysPlain(t *testing.T) {
	w, mr := newRedactionWorld(t)
	session := w.session(t, "token-viewer", mcpSpace)
	res := mustCallOK(t, session, "get_knowledge", map[string]any{"id": "k-viewer"})
	payload := structuredMap(t, res)
	if stringField(t, payload, "content") != "body-of-viewer" {
		t.Fatalf("plain knowledge content changed: %#v", payload["content"])
	}
	if hiddenRefPattern.MatchString(toolBlob(res, nil)) {
		t.Fatal("plain knowledge was rewritten into a ref marker")
	}
	if id, _ := payload["redaction_session_id"].(string); id != "" {
		t.Fatalf("redaction_session_id = %q on a body with no $hidden marker; callers must not have to reveal", id)
	}
	if occurred, ok := payload["redaction_occurred"].(bool); ok && occurred {
		t.Fatal("redaction_occurred = true without a marker")
	}
	if keys := mr.Keys(); len(keys) != 0 {
		t.Fatalf("plain get wrote redis keys %v", keys)
	}
}

func TestMCPGetKnowledge_SixtyFourRefsRedacted(t *testing.T) {
	w, mr := newRedactionWorld(t)
	secrets := hiddenSecrets(redactionRefLimit)
	w.seedKnowledge("viewer", mcpSpace, "k-hidden-64", joinHidden(secrets), types.DEFAULT_RESOURCE)
	session := w.session(t, "token-viewer", mcpSpace)
	res := mustCallOK(t, session, "get_knowledge", map[string]any{"id": "k-hidden-64"})
	blob := toolBlob(res, nil)
	for _, secret := range secrets {
		if leakedSecret(blob, secret) {
			t.Fatalf("64-ref get leaked %s", secret)
		}
	}
	payload := structuredMap(t, res)
	if numberField(t, payload, "redaction_count") != redactionRefLimit {
		t.Fatalf("redaction_count = %d, want %d", numberField(t, payload, "redaction_count"), redactionRefLimit)
	}
	if len(newRefs(stringField(t, payload, "content"))) != redactionRefLimit {
		t.Fatal("64 distinct plaintext markers did not become 64 refs")
	}
	assertEncryptDataMapping(t, w, mr, stringField(t, payload, "redaction_session_id"), secrets...)
}

func TestMCPGetKnowledge_SixtyFiveRefsRejected(t *testing.T) {
	w, mr := newRedactionWorld(t)
	secrets := hiddenSecrets(redactionRefLimit + 1)
	authored := joinHidden(secrets)
	w.seedKnowledge("viewer", mcpSpace, "k-hidden-65", authored, types.DEFAULT_RESOURCE)
	session := w.session(t, "token-viewer", mcpSpace)
	res, err := callTool(t, session, "get_knowledge", map[string]any{"id": "k-hidden-65"})
	blob := toolBlob(res, err)
	if err == nil && res != nil && !res.IsError {
		t.Fatal("get_knowledge succeeded with 65 hidden markers; the call must fail instead of returning a partial plaintext leak")
	}
	for _, secret := range secrets {
		if leakedSecret(blob, secret) {
			t.Fatalf("over-limit error leaked %s", secret)
		}
	}
	for _, secret := range secrets {
		if redisContainsPlaintext(t, w, mr, secret) {
			t.Fatalf("over-limit call stored plaintext %s", secret)
		}
	}
	if got := w.plaintext(w.knowledge.mustGet(mcpSpace, "k-hidden-65").Content); got != authored {
		t.Fatal("rejected read rewrote the stored author marker")
	}
}

func TestMCPSearchKnowledges_RedactsResult(t *testing.T) {
	authored := "检索片段 $hidden[" + redactionSecret + "] 以及 $hidden[ref:tok_old] 与 $hidden[...]"
	w, mr := newRedactionWorld(t)
	w.seedKnowledge("viewer", mcpSpace, "k-search-hidden", authored, types.DEFAULT_RESOURCE)
	w.enableRedactedSearch(t, "k-search-hidden")
	session := w.session(t, "token-viewer", mcpSpace)
	logs := captureLogs(t)

	res := mustCallOK(t, session, "search_knowledges", map[string]any{"query": "检索片段"})
	blob := toolBlob(res, nil)
	payload := structuredMap(t, res)
	content := stringField(t, payload, "content")
	if leakedSecret(blob, redactionSecret) || leakedSecret(content, redactionSecret) {
		t.Fatalf("search_knowledges Result still contains the author plaintext: %s", blob)
	}
	if !strings.Contains(content, "$hidden[ref:tok_old]") || !strings.Contains(content, "$hidden[...]") {
		t.Fatalf("search rewrote a ref or ellipsis marker: %s", content)
	}
	if len(newRefs(content)) != 1 {
		t.Fatalf("search content refs = %v, want one new ref", newRefs(content))
	}
	if !strings.Contains(blob, "$hidden[ref:"+newRefs(content)[0]+"]") {
		t.Fatal("search TextContent omitted the ref form")
	}
	sessionID := stringField(t, payload, "redaction_session_id")
	if !boolField(t, payload, "redaction_occurred") || numberField(t, payload, "redaction_count") != 1 {
		t.Fatalf("search redaction flags = occurred %#v count %#v", payload["redaction_occurred"], payload["redaction_count"])
	}
	assertEncryptDataMapping(t, w, mr, sessionID, redactionSecret)
	if strings.Contains(logs.String(), redactionSecret) {
		t.Fatal("search logs contain the hidden plaintext")
	}
}

func TestMCPRequestSensitiveReveal_IsRegistered(t *testing.T) {
	w := newMCPWorld(t, true)
	session := w.session(t, "token-viewer", mcpSpace)
	listed, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	var reveal *mcp.Tool
	names := map[string]bool{}
	for _, tool := range listed.Tools {
		names[tool.Name] = true
		if tool.Name == redactionToolName {
			reveal = tool
		}
	}
	for _, name := range []string{"create_knowledge", "get_knowledge", "search_knowledges", "update_knowledge"} {
		if !names[name] {
			t.Fatalf("regression: %s missing from tools/list", name)
		}
	}
	if reveal == nil {
		t.Fatalf("%s is not registered", redactionToolName)
	}
	desc := strings.ToLower(reveal.Description)
	if !strings.Contains(desc, "redaction_session_id") || !strings.Contains(desc, "final_text") {
		t.Fatalf("%s description must tell the agent to pass redaction_session_id and final_text, and that the server decides the url: %s", redactionToolName, reveal.Description)
	}
}

func TestMCPRequestSensitiveReveal_HitReturnsURL(t *testing.T) {
	w, _ := newRedactionWorld(t)
	session, sessionID, ref := redactOne(t, w, "token-viewer", mcpSpace, "k-reveal-hit")
	finalText := "答案里保留了 $hidden[ref:" + ref + "] 请用户自己查看。"
	payload, blob := revealCall(t, session, sessionID, finalText)
	if payload["status"] != "reveal_available" {
		t.Fatalf("status = %#v, want reveal_available. body: %s", payload["status"], blob)
	}
	url := stringField(t, payload, "url")
	if leakedSecret(blob, redactionSecret) || strings.Contains(url, redactionSecret) {
		t.Fatal("reveal_available returned the plaintext or put it in the url")
	}
	if strings.Trim(lastPathSegment(url), "/") == sessionID {
		t.Fatalf("reveal url uses the bare redaction_session_id %s; the credential must be a signed token", url)
	}
	if msg, _ := payload["message"].(string); strings.Contains(msg, redactionSecret) {
		t.Fatal("reveal message contains plaintext")
	}
}

func TestMCPRequestSensitiveReveal_NoHitOmitsURL(t *testing.T) {
	w, _ := newRedactionWorld(t)
	session, sessionID, ref := redactOne(t, w, "token-viewer", mcpSpace, "k-reveal-miss")

	t.Run("no_ref", func(t *testing.T) {
		payload, blob := revealCall(t, session, sessionID, "最终答复没有占位符，只是普通总结。")
		assertNoHit(t, payload, blob)
	})
	t.Run("natural_language_mentions_secret", func(t *testing.T) {
		payload, blob := revealCall(t, session, sessionID, "我想到了敏感内容 "+redactionSecret+" 但没有引用占位符。")
		assertNoHit(t, payload, blob)
		if leakedSecret(blob, redactionSecret) {
			t.Fatal("no_hit response echoed the secret from final_text")
		}
	})
	t.Run("foreign_ref", func(t *testing.T) {
		payload, blob := revealCall(t, session, sessionID, "看到 $hidden[ref:tok_not_in_this_session] 而已。")
		assertNoHit(t, payload, blob)
	})
	t.Run("this_session_ref_hits", func(t *testing.T) {
		payload, _ := revealCall(t, session, sessionID, "引用 $hidden[ref:"+ref+"]")
		if payload["status"] != "reveal_available" {
			t.Fatalf("the same session ref was a miss: %#v", payload["status"])
		}
	})
}

func TestMCPRequestSensitiveReveal_UnknownSessionExpired(t *testing.T) {
	w, _ := newRedactionWorld(t)
	session := w.session(t, "token-viewer", mcpSpace)
	payload, blob := revealCall(t, session, "missing-redaction-session", "nothing $hidden[ref:tok_x]")
	if payload["status"] != "session_expired" {
		t.Fatalf("status = %#v, want session_expired for an unknown session. body: %s", payload["status"], blob)
	}
	if urlField(payload) != "" {
		t.Fatalf("expired session returned url %q", urlField(payload))
	}
}

func TestMCPRequestSensitiveReveal_MappingExpiresAfter24h(t *testing.T) {
	w, mr := newRedactionWorld(t)
	session, sessionID, ref := redactOne(t, w, "token-viewer", mcpSpace, "k-reveal-ttl")
	assertMappingTTL(t, w, mr, sessionID)
	payload, _ := revealCall(t, session, sessionID, "$hidden[ref:"+ref+"]")
	if payload["status"] != "reveal_available" {
		t.Fatalf("fresh session status = %#v, want reveal_available", payload["status"])
	}
	mr.FastForward(redactionMappingTTL + time.Hour)
	payload, blob := revealCall(t, session, sessionID, "$hidden[ref:"+ref+"]")
	if payload["status"] != "session_expired" {
		t.Fatalf("status after 24h = %#v, want session_expired. body: %s", payload["status"], blob)
	}
	if urlField(payload) != "" || leakedSecret(blob, redactionSecret) {
		t.Fatal("expired mapping returned a url or the plaintext")
	}
}

func TestMCPRequestSensitiveReveal_OtherUserForbidden(t *testing.T) {
	w, _ := newRedactionWorld(t)
	_, sessionID, ref := redactOne(t, w, "token-viewer", mcpSpace, "k-reveal-owner")
	other := w.session(t, "token-editor", mcpSpace)
	payload, blob := revealCall(t, other, sessionID, "借用 $hidden[ref:"+ref+"]")
	if payload["status"] != "forbidden" {
		t.Fatalf("status = %#v, want forbidden when the session belongs to another user. body: %s", payload["status"], blob)
	}
	if urlField(payload) != "" || leakedSecret(blob, redactionSecret) {
		t.Fatal("foreign session returned a url or the plaintext")
	}
}

func TestMCPRequestSensitiveReveal_OtherSpaceForbidden(t *testing.T) {
	w, _ := newRedactionWorld(t)
	_, sessionID, ref := redactOne(t, w, "token-viewer", mcpSpace, "k-reveal-space")
	otherSpace := w.session(t, "token-viewer", mcpOtherSpace)
	payload, blob := revealCall(t, otherSpace, sessionID, "换空间 $hidden[ref:"+ref+"]")
	if payload["status"] != "forbidden" {
		t.Fatalf("status = %#v, want forbidden when the same user presents the session in another space. body: %s", payload["status"], blob)
	}
	if urlField(payload) != "" || leakedSecret(blob, redactionSecret) {
		t.Fatal("cross-space session returned a url or the plaintext")
	}
}

func TestMCPRequestSensitiveReveal_InvalidArgument(t *testing.T) {
	w, _ := newRedactionWorld(t)
	session, sessionID, ref := redactOne(t, w, "token-viewer", mcpSpace, "k-reveal-args")

	cases := []struct {
		name string
		args map[string]any
	}{
		{"missing_final_text", map[string]any{"redaction_session_id": sessionID}},
		{"empty_final_text", map[string]any{"redaction_session_id": sessionID, "final_text": ""}},
		{"missing_session", map[string]any{"final_text": "$hidden[ref:" + ref + "]"}},
		{"empty_session", map[string]any{"redaction_session_id": "", "final_text": "$hidden[ref:" + ref + "]"}},
		{"final_text_over_100000_bytes", map[string]any{
			"redaction_session_id": sessionID,
			"final_text":           strings.Repeat("x", redactionFinalLimit) + "$hidden[ref:" + ref + "]",
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := callTool(t, session, redactionToolName, tc.args)
			requireTool(t, redactionToolName, err)
			payload := revealPayload(t, res, err)
			if payload["status"] != "invalid_argument" {
				t.Fatalf("status = %#v, want invalid_argument. body: %s", payload["status"], toolBlob(res, err))
			}
			if urlField(payload) != "" || leakedSecret(toolBlob(res, err), redactionSecret) {
				t.Fatal("invalid_argument returned a url or the plaintext")
			}
		})
	}
}

func TestMCPHiddenRedaction_RedisUnavailableDoesNotLeakPlaintext(t *testing.T) {
	authored := "故障 $hidden[" + redactionSecret + "]"
	w, mr := newRedactionWorld(t)
	mr.SetError("ERR redis unavailable")
	w.seedKnowledge("viewer", mcpSpace, "k-redis-down", authored, types.DEFAULT_RESOURCE)
	session := w.session(t, "token-viewer", mcpSpace)

	t.Run("get_knowledge", func(t *testing.T) {
		res, err := callTool(t, session, "get_knowledge", map[string]any{"id": "k-redis-down"})
		blob := toolBlob(res, err)
		if err == nil && (res == nil || !res.IsError) {
			t.Fatal("get_knowledge succeeded while redis is unavailable; the read must fail closed")
		}
		if leakedSecret(blob, redactionSecret) {
			t.Fatal("redis failure degraded to a plaintext outbound read")
		}
	})

	t.Run("search_knowledges", func(t *testing.T) {
		w.enableRedactedSearch(t, "k-redis-down")
		res, err := callTool(t, session, "search_knowledges", map[string]any{"query": "故障"})
		blob := toolBlob(res, err)
		if err == nil && (res == nil || !res.IsError) {
			t.Fatal("search_knowledges succeeded while redis is unavailable")
		}
		if leakedSecret(blob, redactionSecret) {
			t.Fatal("search degraded to plaintext while redis is unavailable")
		}
	})
}

func TestMCPHiddenRedaction_RedisMappingIsEncryptDataWith24hTTL(t *testing.T) {
	w, mr := newRedactionWorld(t)
	_, sessionID, _ := redactOne(t, w, "token-viewer", mcpSpace, "k-encrypt-map")
	assertEncryptDataMapping(t, w, mr, sessionID, redactionSecret)
	assertMappingTTL(t, w, mr, sessionID)
}

func TestMCPWrite_StoresAuthorHiddenMarkerThenGetRedacts(t *testing.T) {
	const authored = "入库保持 $hidden[" + redactionSecret + "] 原文标记"
	w, _ := newRedactionWorld(t)
	session := w.session(t, "token-editor", mcpSpace)

	res, err := callTool(t, session, "create_knowledge", map[string]any{"content": authored})
	if err != nil || res == nil || res.IsError {
		t.Fatalf("create_knowledge failed: %v %s", err, toolText(res))
	}
	if leakedSecret(toolBlob(res, nil), redactionSecret) {
		t.Fatal("create_knowledge echoed the hidden plaintext to the agent")
	}
	id := stringField(t, structuredMap(t, res), "id")
	stored := w.plaintext(w.knowledge.mustGet(mcpSpace, id).Content)
	if stored != authored {
		t.Fatalf("stored plaintext = %q, want the author $hidden[plaintext] marker unchanged", stored)
	}

	got := mustCallOK(t, session, "get_knowledge", map[string]any{"id": id})
	view := toolBlob(got, nil)
	if leakedSecret(view, redactionSecret) {
		t.Fatal("MCP get after create still returned the author plaintext")
	}
	if len(newRefs(stringField(t, structuredMap(t, got), "content"))) != 1 {
		t.Fatal("MCP get after create did not return $hidden[ref:...]")
	}
	if stringField(t, structuredMap(t, got), "redaction_session_id") == "" {
		t.Fatal("MCP get after create omitted redaction_session_id")
	}

	updated := "更新仍入库 $hidden[" + redactionSecretAlt + "]"
	res, err = callTool(t, session, "update_knowledge", map[string]any{"id": id, "content": updated})
	requireTool(t, "update_knowledge", err)
	if err != nil || res == nil || res.IsError {
		t.Fatalf("update_knowledge failed: %v %s", err, toolText(res))
	}
	if leakedSecret(toolBlob(res, nil), redactionSecretAlt) {
		t.Fatal("update_knowledge echoed the hidden plaintext")
	}
	if got := w.plaintext(w.knowledge.mustGet(mcpSpace, id).Content); got != updated {
		t.Fatalf("updated plaintext = %q, want the author marker kept in storage", got)
	}
	got = mustCallOK(t, session, "get_knowledge", map[string]any{"id": id})
	if leakedSecret(toolBlob(got, nil), redactionSecretAlt) {
		t.Fatal("MCP get after update returned the author plaintext")
	}
	content := stringField(t, structuredMap(t, got), "content")
	if len(newRefs(content)) != 1 || strings.Contains(content, redactionSecretAlt) {
		t.Fatalf("MCP get after update content = %s", content)
	}
}

func TestInSiteHiddenDo_DoesNotEmitRefPlaceholders(t *testing.T) {
	// ChatLogic keeps using the in-process worker. MCP refs must not leak into that path.
	worker := mark.NewSensitiveWork()
	got := worker.Do("站内 $hidden[" + redactionSecret + "] 与 $hidden[...]")
	if strings.Contains(got, "$hidden[ref:") {
		t.Fatalf("in-site Do emitted an MCP ref: %s", got)
	}
	if !strings.Contains(got, "$hidden[...]") {
		t.Fatalf("in-site Do rewrote the ellipsis form: %s", got)
	}
	if strings.Contains(got, redactionSecret) {
		t.Fatalf("in-site Do left the plaintext in place: %s", got)
	}
	if undone := worker.Undo(got); !strings.Contains(undone, "$hidden["+redactionSecret+"]") {
		t.Fatalf("in-site Undo did not restore the author marker: %s", undone)
	}
}

func newRedactionWorld(t *testing.T) (*mcpWorld, *miniredis.Miniredis) {
	t.Helper()
	w := newMCPWorld(t, true)
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	setUnexported(w.core, "redisClient", client)
	return w, mr
}

func (w *mcpWorld) enableRedactedSearch(t *testing.T, knowledgeID string) {
	t.Helper()
	plugin := w.core.Plugins.(*fixturePlugin)
	plugin.copyKnowledgeIntoDocs = true
	plugin.rerankKeepsAll = true
	w.vectors.scriptQuery([]types.QueryResult{{
		ID:             knowledgeID + "-vec",
		KnowledgeID:    knowledgeID,
		Cos:            0.99,
		OriginalLength: 32,
	}})
	aiSrv := &srv.AI{}
	setUnexported(aiSrv, "embedDefault", redactionEmbed{})
	setUnexported(aiSrv, "enhanceDefault", redactionChat{})
	setUnexported(w.core.Srv(), "ai", aiSrv)
	setUnexported(w.core, "promptManager", ai.NewPromptManager(nil, ai.MODEL_BASE_LANGUAGE_CN))
}

type redactionEmbed struct{}

func (redactionEmbed) EmbeddingForQuery(context.Context, []string) (ai.EmbeddingResult, error) {
	return ai.EmbeddingResult{Data: [][]float32{{1, 0, 0}}}, nil
}

func (redactionEmbed) EmbeddingForDocument(context.Context, string, []string) (ai.EmbeddingResult, error) {
	return ai.EmbeddingResult{Data: [][]float32{{1, 0, 0}}}, nil
}

type redactionChat struct{}

func (redactionChat) Generate(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error) {
	return nil, fmt.Errorf("contract fixture does not enhance queries")
}

func (redactionChat) Stream(context.Context, []*schema.Message, ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	return nil, fmt.Errorf("contract fixture does not stream")
}

func (c redactionChat) WithTools([]*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	return c, nil
}

func (redactionChat) Config() types.ModelConfig {
	return types.ModelConfig{ModelName: "contract"}
}

func redactOne(t *testing.T, w *mcpWorld, token, spaceID, id string) (*mcp.ClientSession, string, string) {
	t.Helper()
	authored := "标记 $hidden[" + redactionSecret + "]"
	w.seedKnowledge(userIDForToken(token), spaceID, id, authored, types.DEFAULT_RESOURCE)
	session := w.session(t, token, spaceID)
	res := mustCallOK(t, session, "get_knowledge", map[string]any{"id": id})
	payload := structuredMap(t, res)
	content := stringField(t, payload, "content")
	if leakedSecret(toolBlob(res, nil), redactionSecret) {
		t.Fatalf("get_knowledge still returned author plaintext; outbound redaction is required before reveal. body: %s", toolBlob(res, nil))
	}
	refs := newRefs(content)
	if len(refs) != 1 {
		t.Fatalf("redacted content refs = %#v, want one new ref. content: %s", refs, content)
	}
	return session, stringField(t, payload, "redaction_session_id"), refs[0]
}

func mustCallOK(t *testing.T, session *mcp.ClientSession, name string, args any) *mcp.CallToolResult {
	t.Helper()
	res, err := callTool(t, session, name, args)
	requireTool(t, name, err)
	if err != nil || res == nil || res.IsError {
		t.Fatalf("%s failed: %v %s", name, err, toolText(res))
	}
	return res
}

func revealCall(t *testing.T, session *mcp.ClientSession, sessionID, finalText string) (map[string]any, string) {
	t.Helper()
	args := map[string]any{"final_text": finalText}
	if sessionID != "" {
		args["redaction_session_id"] = sessionID
	}
	res, err := callTool(t, session, redactionToolName, args)
	requireTool(t, redactionToolName, err)
	payload := revealPayload(t, res, err)
	return payload, toolBlob(res, err)
}

func revealPayload(t *testing.T, res *mcp.CallToolResult, err error) map[string]any {
	t.Helper()
	if res == nil || res.StructuredContent == nil {
		t.Fatalf("%s response has no structured status: %v %s", redactionToolName, err, toolText(res))
	}
	payload := structuredMap(t, res)
	status, _ := payload["status"].(string)
	switch status {
	case "reveal_available", "no_hit", "session_expired", "forbidden", "invalid_argument":
		return payload
	default:
		t.Fatalf("%s status = %#v, want reveal_available|no_hit|session_expired|forbidden|invalid_argument. body: %s", redactionToolName, payload["status"], toolBlob(res, err))
	}
	return nil
}

func assertNoHit(t *testing.T, payload map[string]any, blob string) {
	t.Helper()
	if payload["status"] != "no_hit" {
		t.Fatalf("status = %#v, want no_hit. body: %s", payload["status"], blob)
	}
	if urlField(payload) != "" {
		t.Fatalf("no_hit returned url %q", urlField(payload))
	}
}

func assertEncryptDataMapping(t *testing.T, w *mcpWorld, mr *miniredis.Miniredis, sessionID string, secrets ...string) {
	t.Helper()
	values := redisStringValues(t, w, mr)
	if len(values) == 0 {
		t.Fatal("redaction stored no redis values; the temp mapping must be written server-side with EncryptData")
	}
	var sawSession bool
	for _, item := range values {
		if strings.Contains(item.key, sessionID) || strings.Contains(item.value, sessionID) {
			sawSession = true
		}
		for _, secret := range secrets {
			if strings.Contains(item.value, secret) {
				t.Fatalf("redis key %s stores the plaintext secret; EncryptData ciphertext is required", item.key)
			}
		}
	}
	if sessionID != "" && !sawSession {
		t.Fatalf("redis keys are not tied to redaction_session_id %s: %v", sessionID, keyNames(values))
	}
	for _, secret := range secrets {
		if !redisDecryptsTo(t, w, values, secret) {
			t.Fatalf("no redis value decrypted via DecryptData to %q; map values must be EncryptData ciphertext (or JSON fields that are)", secret)
		}
	}
}

func assertMappingTTL(t *testing.T, w *mcpWorld, mr *miniredis.Miniredis, sessionID string) {
	t.Helper()
	values := redisStringValues(t, w, mr)
	if len(values) == 0 {
		t.Fatal("no redis mapping to check the 24h ttl")
	}
	ctx := context.Background()
	checked := 0
	for _, item := range values {
		if sessionID != "" && !strings.Contains(item.key, sessionID) && !strings.Contains(item.value, sessionID) {
			continue
		}
		ttl, err := w.core.Redis().TTL(ctx, item.key).Result()
		if err != nil {
			t.Fatalf("ttl %s: %v", item.key, err)
		}
		if ttl < 23*time.Hour || ttl > redactionMappingTTL {
			t.Fatalf("redis key %s ttl = %s, want 24h", item.key, ttl)
		}
		checked++
	}
	if checked == 0 {
		t.Fatalf("no mapping key matched session %s", sessionID)
	}
}

type redisValue struct {
	key, value string
}

func redisStringValues(t *testing.T, w *mcpWorld, mr *miniredis.Miniredis) []redisValue {
	t.Helper()
	ctx := context.Background()
	var out []redisValue
	for _, key := range mr.Keys() {
		value, err := w.core.Redis().Get(ctx, key).Result()
		if err == redis.Nil {
			continue
		}
		if err != nil {
			t.Fatalf("redis get %s: %v", key, err)
		}
		out = append(out, redisValue{key: key, value: value})
	}
	return out
}

func redisContainsPlaintext(t *testing.T, w *mcpWorld, mr *miniredis.Miniredis, secret string) bool {
	t.Helper()
	for _, item := range redisStringValues(t, w, mr) {
		if strings.Contains(item.value, secret) {
			return true
		}
	}
	return false
}

func redisDecryptsTo(t *testing.T, w *mcpWorld, values []redisValue, secret string) bool {
	t.Helper()
	for _, item := range values {
		for _, candidate := range ciphertextCandidates(item.value) {
			plain, err := w.core.DecryptData([]byte(candidate))
			if err != nil {
				continue
			}
			if strings.Contains(string(plain), secret) {
				if string(plain) == candidate {
					t.Fatalf("DecryptData returned the stored redis value unchanged for key %s; that value is not EncryptData ciphertext", item.key)
				}
				return true
			}
		}
	}
	return false
}

func ciphertextCandidates(value string) []string {
	out := []string{value}
	var parsed any
	if json.Unmarshal([]byte(value), &parsed) == nil {
		var walk func(any)
		walk = func(node any) {
			switch typed := node.(type) {
			case string:
				out = append(out, typed)
			case map[string]any:
				for _, child := range typed {
					walk(child)
				}
			case []any:
				for _, child := range typed {
					walk(child)
				}
			}
		}
		walk(parsed)
	}
	return out
}

func keyNames(values []redisValue) []string {
	names := make([]string, 0, len(values))
	for _, item := range values {
		names = append(names, item.key)
	}
	return names
}

func newRefs(content string) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, match := range hiddenRefPattern.FindAllStringSubmatch(content, -1) {
		if match[1] == "tok_old" {
			continue
		}
		if _, ok := seen[match[1]]; ok {
			continue
		}
		seen[match[1]] = struct{}{}
		out = append(out, match[1])
	}
	return out
}

func leakedSecret(blob, secret string) bool {
	stripped := hiddenRefPattern.ReplaceAllString(blob, "")
	stripped = strings.ReplaceAll(stripped, "$hidden[...]", "")
	return strings.Contains(stripped, secret)
}

func hiddenSecrets(n int) []string {
	out := make([]string, n)
	for i := 0; i < n; i++ {
		out[i] = fmt.Sprintf("HIDDENPLAINTEXT%02d", i)
	}
	return out
}

func joinHidden(secrets []string) string {
	parts := make([]string, len(secrets))
	for i, secret := range secrets {
		parts[i] = "$hidden[" + secret + "]"
	}
	return strings.Join(parts, " ")
}

func boolField(t *testing.T, payload map[string]any, key string) bool {
	t.Helper()
	value, ok := payload[key].(bool)
	if !ok {
		t.Fatalf("structured %s = %#v, want a bool", key, payload[key])
	}
	return value
}

func numberField(t *testing.T, payload map[string]any, key string) int {
	t.Helper()
	value, ok := payload[key].(float64)
	if !ok {
		t.Fatalf("structured %s = %#v, want a number", key, payload[key])
	}
	return int(value)
}

func urlField(payload map[string]any) string {
	value, _ := payload["url"].(string)
	return strings.TrimSpace(value)
}

func lastPathSegment(raw string) string {
	raw = strings.TrimSpace(raw)
	if i := strings.Index(raw, "?"); i >= 0 {
		raw = raw[:i]
	}
	raw = strings.TrimRight(raw, "/")
	if i := strings.LastIndex(raw, "/"); i >= 0 {
		return raw[i+1:]
	}
	return raw
}

func captureLogs(t *testing.T) *strings.Builder {
	t.Helper()
	var buf strings.Builder
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &buf
}
