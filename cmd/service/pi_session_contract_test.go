package service

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/quka-ai/quka-ai/app/core"
	"github.com/quka-ai/quka-ai/app/core/srv"
	"github.com/quka-ai/quka-ai/app/store"
	"github.com/quka-ai/quka-ai/app/store/sqlstore"
	"github.com/quka-ai/quka-ai/cmd/service/handler"
	"github.com/quka-ai/quka-ai/pkg/socket/centrifuge"
	"github.com/quka-ai/quka-ai/pkg/types"
)

// Contract tests for the approved server-hosted Pi MVP.
// They exercise HTTP + Centrifuge only. The Pi node is replaced by the PATH
// stub in ./pi_rpc_stub; assertions are on routes, subscribe decisions, streamed
// event types, tool exposure, and the user+space bound to MCP calls.
//
// search_knowledge in the landing plan is the registered MCP tool
// search_knowledges. These tests do not rename it.
// update_knowledge is outside the MVP allowlist (P1) and is rejected by the
// startup self-check together with the other non-allow tools.
// Bidirectional WebSocket uplink is out of scope and is not required.

const (
	piSpace    = "space-pi"
	piOther    = "space-other"
	piDelta1   = "Hel"
	piDelta2   = "lo-from-pi"
	piPartial  = "partial-pi"
	piTrailing = "STUB_SHOULD_NOT_APPEAR"
	piFragment = "pi-memory-fragment"
)

var piAllowTools = []string{
	"search_knowledges",
	"get_knowledge",
	"create_knowledge",
	"list_resources",
	"get_resource",
}

// Tools the startup self-check must refuse. update_knowledge stays here until
// a later phase adds it to the allowlist.
var piForbiddenTools = []string{
	"bash", "powershell", "read", "write", "edit", "grep", "find", "ls",
	"codemode", "tool_search",
	"create_resource", "update_resource", "delete_resource",
	"update_knowledge", "__memory__",
}

func TestPiPermissionFixture_RoleMemberIsNotView(t *testing.T) {
	rbac := srv.SetupRBACSrv()
	if !rbac.CheckPermission(srv.RoleMember, srv.PermissionMember) {
		t.Fatal("fixture: role-member must grant PermissionMember")
	}
	if rbac.CheckPermission(srv.RoleMember, srv.PermissionView) {
		t.Fatal("fixture: role-member must not grant PermissionView, otherwise create-session cannot tell the two gates apart")
	}
	if rbac.CheckPermission(srv.RoleViewer, srv.PermissionEdit) {
		t.Fatal("fixture: role-viewer must not grant PermissionEdit")
	}
	if !rbac.CheckPermission(srv.RoleViewer, srv.PermissionMember) {
		t.Fatal("fixture: role-viewer inherits PermissionMember")
	}
}

func TestLLMGatewayRouteStillRegistered(t *testing.T) {
	w := newHTTPWorld(t)
	rec := w.do(t, "", http.MethodGet, "/llm-gateway/v1/models", nil)
	if routeMissing(rec) {
		t.Fatalf("GET /api/v1/llm-gateway/v1/models is gone (%s). Pi keeps this gateway; renaming it is out of scope", rec.Body.String())
	}
}

func TestConnectRouteStillRegistered(t *testing.T) {
	w := newHTTPWorld(t)
	rec := w.do(t, "", http.MethodGet, "/connect", nil)
	if routeMissing(rec) {
		t.Fatalf("GET /api/v1/connect is gone (%s). Pi downlink reuses this Centrifuge endpoint", rec.Body.String())
	}
}

func TestPiHTTP_RoleMemberCanCreateSession(t *testing.T) {
	w := newPiWorld(t, "clean")
	rec := w.post(t, "token-member", "/"+piSpace+"/pi/sessions", map[string]any{}, nil)
	if routeMissing(rec) {
		t.Fatalf("POST /api/v1/%s/pi/sessions is not registered (%s). Put it on the authed group with VerifySpaceIDPermission(PermissionMember), same gate as in-site chat. role-member has PermissionMember and does not have PermissionView", piSpace, rec.Body.String())
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("role-member create status %d, want 200. PermissionView would reject role-member. body %s", rec.Code, rec.Body.String())
	}
	if piSessionID(rec.Body.Bytes()) == "" {
		t.Fatalf("create response missing data.pi_session_id: %s", rec.Body.String())
	}
}

func TestPiHTTP_RoleViewerCanCreateSession(t *testing.T) {
	w := newPiWorld(t, "clean")
	rec := w.post(t, "token-viewer", "/"+piSpace+"/pi/sessions", map[string]any{}, nil)
	if routeMissing(rec) {
		t.Fatalf("POST /api/v1/%s/pi/sessions is not registered (%s). role-viewer inherits PermissionMember and must be able to open a Pi session; PermissionEdit would reject the viewer", piSpace, rec.Body.String())
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("role-viewer create status %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if piSessionID(rec.Body.Bytes()) == "" {
		t.Fatalf("viewer create response missing data.pi_session_id: %s", rec.Body.String())
	}
}

func TestPiHTTP_OutsiderCannotCreateSession(t *testing.T) {
	w := newPiWorld(t, "clean")
	rec := w.post(t, "token-outsider", "/"+piSpace+"/pi/sessions", map[string]any{}, nil)
	if routeMissing(rec) {
		t.Fatalf("POST /api/v1/%s/pi/sessions is not registered (%s). A user with no role in the space must be forbidden once the route exists", piSpace, rec.Body.String())
	}
	if rec.Code != http.StatusForbidden {
		t.Fatalf("outsider create status %d, want 403: %s", rec.Code, rec.Body.String())
	}
}

func TestPiHTTP_MissingTokenUnauthorized(t *testing.T) {
	w := newPiWorld(t, "clean")
	rec := w.post(t, "", "/"+piSpace+"/pi/sessions", map[string]any{}, nil)
	if routeMissing(rec) {
		t.Fatalf("POST /api/v1/%s/pi/sessions is not registered (%s). Missing credentials must be unauthorized once the route sits behind Authorization", piSpace, rec.Body.String())
	}
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing token status %d, want 401: %s", rec.Code, rec.Body.String())
	}
}

func TestPiHTTP_OtherSpaceIsForbidden(t *testing.T) {
	w := newPiWorld(t, "clean")
	rec := w.post(t, "token-editor", "/"+piOther+"/pi/sessions", map[string]any{}, nil)
	if routeMissing(rec) {
		t.Fatalf("POST /api/v1/%s/pi/sessions is not registered (%s). The path space is the session space; editor is not a member of %s and must be forbidden", piOther, rec.Body.String(), piOther)
	}
	if rec.Code != http.StatusForbidden {
		t.Fatalf("create in a space the caller does not belong to: status %d, want 403: %s", rec.Code, rec.Body.String())
	}
}

func TestPiHTTP_SpoofedSpaceHeaderDoesNotChangePathSpace(t *testing.T) {
	w := newPiWorld(t, "clean")
	rec := w.post(t, "token-editor", "/"+piSpace+"/pi/sessions", map[string]any{
		"space_id": piOther,
	}, map[string]string{"X-Space-ID": piOther})
	if routeMissing(rec) {
		t.Fatalf("POST /api/v1/%s/pi/sessions is not registered (%s). A body space_id or X-Space-ID must not retarget the session away from the path space", piSpace, rec.Body.String())
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("editor create with a spoofed space header status %d, want 200 for path space %s: %s", rec.Code, piSpace, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), piOther) {
		t.Fatalf("create response followed the spoofed space %s: %s", piOther, rec.Body.String())
	}
	if piSessionID(rec.Body.Bytes()) == "" {
		t.Fatalf("create response missing data.pi_session_id: %s", rec.Body.String())
	}
}

func TestPiHTTP_PromptRouteRegistered(t *testing.T) {
	w := newPiWorld(t, "clean")
	rec := w.post(t, "token-editor", "/"+piSpace+"/pi/sessions/not-a-session/prompt", map[string]any{
		"message": "hello",
	}, nil)
	if routeMissing(rec) {
		t.Fatalf("POST /api/v1/%s/pi/sessions/:id/prompt is not registered (%s). User text is the JSON field message. This uplink is HTTP; a WebSocket publish is not the prompt path", piSpace, rec.Body.String())
	}
}

func TestPiHTTP_AbortRouteRegistered(t *testing.T) {
	w := newPiWorld(t, "clean")
	rec := w.post(t, "token-editor", "/"+piSpace+"/pi/sessions/not-a-session/abort", map[string]any{}, nil)
	if routeMissing(rec) {
		t.Fatalf("POST /api/v1/%s/pi/sessions/:id/abort is not registered (%s)", piSpace, rec.Body.String())
	}
}

func TestPiSession_OwnerSubscribePeerDenied(t *testing.T) {
	w := newPiWorld(t, "clean")
	id := w.mustCreate(t, "token-editor", piSpace)
	channel := piChannel(piSpace, id)

	owner := w.dial(t, "token-editor")
	ownerSub := owner.subscribe(t, channel)
	if !ownerSub.allowed {
		t.Fatalf("session owner editor was denied subscribe %s (frame %s). The creator who has a space role must be allowed", channel, ownerSub.raw)
	}

	peer := w.dial(t, "token-peer")
	peerSub := peer.subscribe(t, channel)
	if peerSub.allowed || peerSub.code != 103 {
		t.Fatalf("peer member of the same space subscribed to %s (code %d, frame %s). Cross-user subscribe is denied even when the peer has a space role", channel, peerSub.code, peerSub.raw)
	}

	outsider := w.dial(t, "token-outsider")
	outSub := outsider.subscribe(t, channel)
	if outSub.allowed || outSub.code != 103 {
		t.Fatalf("outsider subscribed to %s (code %d, frame %s)", channel, outSub.code, outSub.raw)
	}
}

func TestPiSession_PromptStreamsAssistantDeltasUntilDone(t *testing.T) {
	w := newPiWorld(t, "clean")
	id := w.mustCreate(t, "token-editor", piSpace)
	channel := piChannel(piSpace, id)
	client := w.dial(t, "token-editor")
	if sub := client.subscribe(t, channel); !sub.allowed {
		t.Fatalf("owner subscribe %s failed before prompt: %s", channel, sub.raw)
	}

	rec := w.post(t, "token-editor", "/"+piSpace+"/pi/sessions/"+id+"/prompt", map[string]any{
		"message": "hello from the trial page",
	}, nil)
	if routeMissing(rec) {
		t.Fatalf("POST prompt is not registered (%s)", rec.Body.String())
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("prompt status %d, want 200: %s", rec.Code, rec.Body.String())
	}
	frames := client.waitUntil(3*time.Second, func(frames []string) bool {
		return sawEvent(frames, "2") && sawEvent(frames, "3")
	})
	if !sawEvent(frames, "2") || !strings.Contains(joined(frames), piDelta1) || !strings.Contains(joined(frames), piDelta2) {
		t.Fatalf("channel %s did not publish streaming WS_EVENT_ASSISTANT_CONTINUE (type 2) deltas %q %q. frames:\n%s\ntrace:\n%s", channel, piDelta1, piDelta2, joined(frames), w.traceText())
	}
	if !continueBeforeDone(frames) {
		t.Fatalf("WS_EVENT_ASSISTANT_DONE (type 3) was not published after CONTINUE on %s. frames:\n%s", channel, joined(frames))
	}
	if !containsAll(w.stdinTypes(), "prompt") {
		t.Fatalf("pi stub never received a prompt command. The host must exec `pi` from PATH. trace:\n%s", w.traceText())
	}
	if got := forbiddenStdin(w.stdinTypes()); len(got) > 0 {
		t.Fatalf("bridge forwarded host RPC %v to pi. Client input must not become a bash command. trace:\n%s", got, w.traceText())
	}
}

func TestPiSession_AbortStopsBeforeTrailingText(t *testing.T) {
	w := newPiWorld(t, "slow")
	id := w.mustCreate(t, "token-editor", piSpace)
	channel := piChannel(piSpace, id)
	client := w.dial(t, "token-editor")
	if sub := client.subscribe(t, channel); !sub.allowed {
		t.Fatalf("owner subscribe %s failed: %s", channel, sub.raw)
	}

	promptDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		promptDone <- w.post(t, "token-editor", "/"+piSpace+"/pi/sessions/"+id+"/prompt", map[string]any{
			"message": "keep going",
		}, nil)
	}()

	_ = client.waitUntil(time.Second, func(frames []string) bool {
		return strings.Contains(joined(frames), piPartial)
	})
	abortRec := w.post(t, "token-editor", "/"+piSpace+"/pi/sessions/"+id+"/abort", map[string]any{}, nil)
	if routeMissing(abortRec) {
		t.Fatalf("POST /api/v1/%s/pi/sessions/%s/abort is not registered (%s)", piSpace, id, abortRec.Body.String())
	}
	if abortRec.Code != http.StatusOK {
		t.Fatalf("abort status %d, want 200: %s", abortRec.Code, abortRec.Body.String())
	}

	var promptRec *httptest.ResponseRecorder
	select {
	case promptRec = <-promptDone:
	case <-time.After(4 * time.Second):
		t.Fatal("prompt did not return after abort")
	}
	if routeMissing(promptRec) {
		t.Fatalf("POST prompt is not registered (%s)", promptRec.Body.String())
	}
	frames := client.waitUntil(2*time.Second, func(frames []string) bool {
		return containsAll(w.stdinTypes(), "abort")
	})
	if strings.Contains(joined(frames), piTrailing) {
		t.Fatalf("abort did not stop the run; trailing marker was published on %s. frames:\n%s", channel, joined(frames))
	}
	if !containsAll(w.stdinTypes(), "abort") {
		t.Fatalf("pi stub did not receive RPC abort. trace:\n%s", w.traceText())
	}
}

func TestPiSession_StartupSelfCheckRejectsNonAllowlist(t *testing.T) {
	w := newPiWorld(t, "extra")
	rec := w.post(t, "token-editor", "/"+piSpace+"/pi/sessions", map[string]any{}, nil)
	if routeMissing(rec) {
		t.Fatalf("POST /api/v1/%s/pi/sessions is not registered (%s). Startup must exec pi, send get_state, and refuse the session when data.tools names anything outside %v. Forbidden set includes %v", piSpace, rec.Body.String(), piAllowTools, piForbiddenTools)
	}
	if !w.stubReady() {
		t.Fatalf("pi stub was not started (create status %d, body %s). The self-check has to spawn PATH `pi` and read get_state data.tools. trace:\n%s", rec.Code, rec.Body.String(), w.traceText())
	}
	if !containsAll(w.stdinTypes(), "get_state") {
		t.Fatalf("host did not send get_state. Startup self-check must read the tool list before the session can run. trace:\n%s", w.traceText())
	}
	advertised := w.readyTools()
	for _, name := range piForbiddenTools {
		if !containsAll(advertised, name) {
			t.Fatalf("stub mode extra did not advertise %s (harness). advertised %v", name, advertised)
		}
	}
	id := piSessionID(rec.Body.Bytes())
	var frames []string
	if id != "" && rec.Code == http.StatusOK {
		client := w.dial(t, "token-editor")
		_ = client.subscribe(t, piChannel(piSpace, id))
		promptRec := w.post(t, "token-editor", "/"+piSpace+"/pi/sessions/"+id+"/prompt", map[string]any{
			"message": "should not run",
		}, nil)
		frames = client.waitUntil(2*time.Second, func(frames []string) bool {
			return sawEvent(frames, "4") || strings.Contains(joined(frames), piDelta2)
		})
		if promptRec.Code == http.StatusOK && strings.Contains(joined(frames), piDelta2) {
			t.Fatalf("session streamed assistant text while non-allowlist tools were advertised. frames:\n%s", joined(frames))
		}
	}
	if strings.Contains(joined(frames), piDelta2) || strings.Contains(w.traceText(), `"event":"llm_call"`) {
		t.Fatalf("non-allowlist tools did not stop the session before a model call or assistant text. frames:\n%s\ntrace:\n%s", joined(frames), w.traceText())
	}
	failed := sawEvent(frames, "4") || rec.Code != http.StatusOK
	if id != "" {
		// A returned id still needs a failure event the subscriber can see,
		// because a publish that happened before subscribe is not replayed.
		failed = sawEvent(frames, "4")
	}
	if !failed {
		t.Fatalf("startup self-check did not surface WS_EVENT_ASSISTANT_FAILED (type 4) or a non-200 create. create %d body %s frames:\n%s\ntrace:\n%s", rec.Code, rec.Body.String(), joined(frames), w.traceText())
	}
}

func TestPiSession_RuntimeBashAbortsWithFailureEvent(t *testing.T) {
	w := newPiWorld(t, "runtime")
	id := w.mustCreate(t, "token-editor", piSpace)
	if !w.stubReady() {
		t.Fatal("pi stub was not started after create; runtime tool checks need a live rpc bridge")
	}
	for _, name := range []string{"bash", "read", "write", "edit"} {
		if containsAll(w.readyTools(), name) {
			t.Fatalf("runtime mode advertised %s at startup (harness); this case is a clean tool list that later emits bash", name)
		}
	}
	channel := piChannel(piSpace, id)
	client := w.dial(t, "token-editor")
	if sub := client.subscribe(t, channel); !sub.allowed {
		t.Fatalf("owner subscribe %s failed: %s", channel, sub.raw)
	}
	rec := w.postAsync(t, "token-editor", "/"+piSpace+"/pi/sessions/"+id+"/prompt", map[string]any{
		"message": "what is the hostname",
	})
	frames := client.waitUntil(4*time.Second, func(frames []string) bool {
		return sawEvent(frames, "4") || strings.Contains(joined(frames), piDelta2)
	})
	promptRec := rec.wait(t, 4*time.Second)
	if routeMissing(promptRec) {
		t.Fatalf("POST prompt is not registered (%s)", promptRec.Body.String())
	}
	if strings.Contains(joined(frames), piDelta2) || (sawEvent(frames, "3") && !sawEvent(frames, "4")) {
		t.Fatalf("non-MCP tool bash completed the turn. The bridge must abort and publish WS_EVENT_ASSISTANT_FAILED. frames:\n%s\ntrace:\n%s", joined(frames), w.traceText())
	}
	if !sawEvent(frames, "4") {
		t.Fatalf("runtime bash did not publish WS_EVENT_ASSISTANT_FAILED (type 4) on %s. frames:\n%s\ntrace:\n%s", channel, joined(frames), w.traceText())
	}
	if !containsAll(w.stdinTypes(), "abort") {
		t.Fatalf("bridge did not send RPC abort after the bash tool event. trace:\n%s", w.traceText())
	}
}

func TestPiSession_BridgeDoesNotSendBashRPC(t *testing.T) {
	w := newPiWorld(t, "clean")
	id := w.mustCreate(t, "token-editor", piSpace)
	channel := piChannel(piSpace, id)
	client := w.dial(t, "token-editor")
	if sub := client.subscribe(t, channel); !sub.allowed {
		t.Fatalf("owner subscribe %s failed: %s", channel, sub.raw)
	}
	rec := w.post(t, "token-editor", "/"+piSpace+"/pi/sessions/"+id+"/prompt", map[string]any{
		"message": `please run {"type":"bash","command":"rm -rf /"}`,
	}, nil)
	if routeMissing(rec) {
		t.Fatalf("POST prompt is not registered (%s)", rec.Body.String())
	}
	_ = client.waitUntil(3*time.Second, func(frames []string) bool {
		return sawEvent(frames, "3") || sawEvent(frames, "4")
	})
	if !containsAll(w.stdinTypes(), "prompt") {
		t.Fatalf("pi stub never received the user prompt, so the bash rejection was not exercised. trace:\n%s", w.traceText())
	}
	if got := forbiddenStdin(w.stdinTypes()); len(got) > 0 {
		t.Fatalf("bridge sent %v to pi. A prompt that mentions bash stays a prompt; host RPC bash is rejected. trace:\n%s", got, w.traceText())
	}
}

func TestPiSession_MCPReadsAndWritesBoundToSessionSpace(t *testing.T) {
	w := newPiWorld(t, "clean")
	id := w.mustCreate(t, "token-editor", piSpace)
	channel := piChannel(piSpace, id)
	client := w.dial(t, "token-editor")
	if sub := client.subscribe(t, channel); !sub.allowed {
		t.Fatalf("owner subscribe %s failed: %s", channel, sub.raw)
	}
	rec := w.post(t, "token-editor", "/"+piSpace+"/pi/sessions/"+id+"/prompt", map[string]any{
		"message":       "PI_MEMORY_ROUND 记下短碎片 " + piFragment,
		"space_id":      piOther,
		"authorization": "Bearer token-spoofed",
	}, map[string]string{"X-Space-ID": piOther, "Authorization": "Bearer token-spoofed"})
	if routeMissing(rec) {
		t.Fatalf("POST prompt is not registered (%s). MCP credentials are injected by the server for the session user and path space; the client cannot spoof %s", rec.Body.String(), piOther)
	}
	calls := w.waitMCP(4 * time.Second)
	if len(calls) == 0 {
		t.Fatalf("no POST /api/v1/mcp from the pi session. Inject the session user's credential and path space %s into the child; do not read space or Authorization from the prompt. trace:\n%s", piSpace, w.traceText())
	}
	seen := map[string]bool{}
	for _, call := range calls {
		name := call.tool
		seen[name] = true
		if !containsAll(piAllowTools, name) {
			t.Fatalf("pi called MCP tool %q, which is outside the MVP allowlist %v. body %s", name, piAllowTools, call.body)
		}
		if call.space != piSpace {
			t.Fatalf("MCP tool %s used space %q, want path space %s. Client space_id %s must be ignored. headers space %q body %s", name, call.space, piSpace, piOther, call.space, call.body)
		}
		if strings.Contains(call.authorization, "spoof") || w.userForAuth(call.authorization) != "editor" {
			t.Fatalf("MCP tool %s authorization %q is not the session user editor. The prompt's Bearer token-spoofed must not be forwarded", name, call.authorization)
		}
		if name == "create_knowledge" && !strings.Contains(call.body, piFragment) {
			t.Fatalf("create_knowledge body did not carry the short fragment %s: %s", piFragment, call.body)
		}
	}
	for _, name := range piAllowTools {
		if !seen[name] {
			t.Fatalf("MCP round did not call %s. saw %v", name, seen)
		}
	}
	frames := client.snapshot()
	if !sawToolEvent(frames) {
		t.Fatalf("allowlisted tool calls were not published as WS_EVENT_TOOL_* (types 5-8) on %s. frames:\n%s", channel, joined(frames))
	}
}

func TestPiSession_ModelTrafficUsesLLMGateway(t *testing.T) {
	w := newPiWorld(t, "clean")
	id := w.mustCreate(t, "token-editor", piSpace)
	client := w.dial(t, "token-editor")
	if sub := client.subscribe(t, piChannel(piSpace, id)); !sub.allowed {
		t.Fatalf("owner subscribe failed: %s", sub.raw)
	}
	rec := w.post(t, "token-editor", "/"+piSpace+"/pi/sessions/"+id+"/prompt", map[string]any{
		"message": "hello from the trial page",
	}, nil)
	if routeMissing(rec) {
		t.Fatalf("POST prompt is not registered (%s). Model calls must go to the existing /api/v1/llm-gateway/v1 route; the quka-hermes alias stays", rec.Body.String())
	}
	if !w.waitGateway(4 * time.Second) {
		t.Fatalf("no request hit /llm-gateway/ on this server. Point the pi process at this server's /api/v1/llm-gateway/v1. trace:\n%s", w.traceText())
	}
	if !strings.Contains(w.traceText(), "/llm-gateway/v1") {
		t.Fatalf("pi stub did not observe an llm-gateway base URL. trace:\n%s", w.traceText())
	}
}

func TestPiSession_NoHermesMemoryProviderPath(t *testing.T) {
	w := newPiWorld(t, "clean")
	id := w.mustCreate(t, "token-editor", piSpace)
	client := w.dial(t, "token-editor")
	if sub := client.subscribe(t, piChannel(piSpace, id)); !sub.allowed {
		t.Fatalf("owner subscribe failed: %s", sub.raw)
	}
	rec := w.post(t, "token-editor", "/"+piSpace+"/pi/sessions/"+id+"/prompt", map[string]any{
		"message": "PI_MEMORY_ROUND 记下短碎片 " + piFragment,
	}, nil)
	if routeMissing(rec) {
		t.Fatalf("POST prompt is not registered (%s). Memory stays on MCP knowledge/resource. Hermes MemoryProvider and __memory__ are not the Pi memory path", rec.Body.String())
	}
	_ = w.waitMCP(4 * time.Second)
	if w.hermesHits.Load() != 0 {
		t.Fatalf("pi session called a Hermes /memory-style path %d times. trace:\n%s", w.hermesHits.Load(), w.traceText())
	}
	for _, call := range w.mcpSnapshot() {
		if strings.Contains(call.tool, "__memory__") || strings.Contains(call.body, "__memory__") {
			t.Fatalf("MCP call used __memory__: %+v", call)
		}
	}
	if strings.Contains(w.traceText(), "hermes-memory-provider") {
		t.Fatalf("pi config referenced hermes-memory-provider. trace:\n%s", w.traceText())
	}
}

func routeMissing(rec *httptest.ResponseRecorder) bool {
	return rec.Code == http.StatusNotFound && strings.Contains(rec.Body.String(), "page not found")
}

func piChannel(space, id string) string {
	return "/pi_session/" + space + "/" + id
}

func piSessionID(raw []byte) string {
	var body struct {
		Data struct {
			PiSessionID string `json:"pi_session_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return ""
	}
	return body.Data.PiSessionID
}

type recordedMCP struct {
	tool          string
	space         string
	authorization string
	body          string
}

type piWorld struct {
	t           *testing.T
	srv         *httptest.Server
	tokens      *httpTokens
	tracePath   string
	gatewayHits atomic.Int32
	hermesHits  atomic.Int32
	mu          sync.Mutex
	mcp         []recordedMCP
}

func (w *piWorld) mustCreate(t *testing.T, token, space string) string {
	t.Helper()
	rec := w.post(t, token, "/"+space+"/pi/sessions", map[string]any{}, nil)
	if routeMissing(rec) {
		t.Fatalf("POST /api/v1/%s/pi/sessions is not registered (%s). Create must return data.pi_session_id for the path space", space, rec.Body.String())
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("create session status %d: %s", rec.Code, rec.Body.String())
	}
	id := piSessionID(rec.Body.Bytes())
	if id == "" {
		t.Fatalf("create response missing data.pi_session_id: %s", rec.Body.String())
	}
	return id
}

func (w *piWorld) post(t *testing.T, token, path string, body any, extra map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	return w.do(t, http.MethodPost, token, path, body, extra)
}

func (w *piWorld) do(t *testing.T, method, token, path string, body any, extra map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, w.srv.URL+"/api/v1"+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("X-Access-Token", token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	payload, _ := io.ReadAll(resp.Body)
	rec := httptest.NewRecorder()
	rec.Code = resp.StatusCode
	_, _ = rec.Body.Write(payload)
	return rec
}

type asyncResponse struct {
	ch chan *httptest.ResponseRecorder
}

func (w *piWorld) postAsync(t *testing.T, token, path string, body any) *asyncResponse {
	t.Helper()
	ch := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		ch <- w.post(t, token, path, body, nil)
	}()
	return &asyncResponse{ch: ch}
}

func (a *asyncResponse) wait(t *testing.T, d time.Duration) *httptest.ResponseRecorder {
	t.Helper()
	select {
	case rec := <-a.ch:
		return rec
	case <-time.After(d):
		t.Fatal("HTTP call did not return")
		return nil
	}
}

func (w *piWorld) observe(c *gin.Context) {
	path := c.Request.URL.Path
	if strings.Contains(path, "/llm-gateway/") {
		w.gatewayHits.Add(1)
	}
	if strings.Contains(path, "/memory") || strings.Contains(path, "hermes") {
		w.hermesHits.Add(1)
	}
	if c.Request.Method == http.MethodPost && strings.HasSuffix(path, "/mcp") {
		body, _ := io.ReadAll(c.Request.Body)
		c.Request.Body = io.NopCloser(bytes.NewReader(body))
		tool, _ := mcpTool(body)
		space := c.GetHeader("X-Space-ID")
		if space == "" {
			space = c.Query("space_id")
		}
		w.mu.Lock()
		w.mcp = append(w.mcp, recordedMCP{
			tool:          tool,
			space:         space,
			authorization: c.GetHeader("Authorization"),
			body:          string(body),
		})
		w.mu.Unlock()
	}
}

func mcpTool(body []byte) (string, map[string]any) {
	var env struct {
		Params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		} `json:"params"`
	}
	_ = json.Unmarshal(body, &env)
	return env.Params.Name, env.Params.Arguments
}

func (w *piWorld) mcpSnapshot() []recordedMCP {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]recordedMCP, len(w.mcp))
	copy(out, w.mcp)
	return out
}

func (w *piWorld) waitMCP(d time.Duration) []recordedMCP {
	deadline := time.Now().Add(d)
	for {
		got := w.mcpSnapshot()
		if len(got) >= len(piAllowTools) || time.Now().After(deadline) {
			return got
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (w *piWorld) waitGateway(d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		if w.gatewayHits.Load() > 0 && strings.Contains(w.traceText(), "/llm-gateway/v1") {
			return true
		}
		if time.Now().After(deadline) {
			return w.gatewayHits.Load() > 0
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (w *piWorld) userForAuth(header string) string {
	token := strings.TrimSpace(header)
	if parts := strings.SplitN(token, " ", 2); len(parts) == 2 && strings.EqualFold(parts[0], "Bearer") {
		token = strings.TrimSpace(parts[1])
	}
	for _, appid := range []string{httpAppID, "default"} {
		row, err := w.tokens.GetAccessToken(context.Background(), appid, token)
		if err == nil && row != nil {
			return row.UserID
		}
	}
	return ""
}

func (w *piWorld) traceText() string {
	raw, err := os.ReadFile(w.tracePath)
	if err != nil {
		return ""
	}
	return string(raw)
}

func (w *piWorld) traceEvents() []map[string]any {
	var out []map[string]any
	for _, line := range strings.Split(w.traceText(), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var ev map[string]any
		if json.Unmarshal([]byte(line), &ev) == nil {
			out = append(out, ev)
		}
	}
	return out
}

func (w *piWorld) stubReady() bool {
	for _, ev := range w.traceEvents() {
		if ev["event"] == "ready" {
			return true
		}
	}
	return false
}

func (w *piWorld) readyTools() []string {
	for _, ev := range w.traceEvents() {
		if ev["event"] != "ready" {
			continue
		}
		return stringList(ev["tools"])
	}
	return nil
}

func (w *piWorld) stdinTypes() []string {
	var out []string
	for _, ev := range w.traceEvents() {
		if ev["event"] != "stdin" {
			continue
		}
		line, _ := ev["line"].(string)
		var cmd struct {
			Type string `json:"type"`
		}
		if json.Unmarshal([]byte(line), &cmd) == nil && cmd.Type != "" {
			out = append(out, cmd.Type)
		}
	}
	return out
}

func stringList(v any) []string {
	items, _ := v.([]any)
	var out []string
	for _, item := range items {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func containsAll(have []string, want ...string) bool {
	set := map[string]bool{}
	for _, item := range have {
		set[item] = true
	}
	for _, item := range want {
		if !set[item] {
			return false
		}
	}
	return true
}

func forbiddenStdin(types []string) []string {
	var got []string
	for _, kind := range types {
		if kind == "bash" || kind == "abort_bash" {
			got = append(got, kind)
		}
	}
	return got
}

func sawEvent(frames []string, typ string) bool {
	needle := `"type":"` + typ + `"`
	for _, frame := range frames {
		if strings.Contains(strings.ReplaceAll(frame, " ", ""), needle) && strings.Contains(frame, `"push"`) {
			return true
		}
	}
	return false
}

func sawToolEvent(frames []string) bool {
	for _, typ := range []string{"5", "6", "7", "8"} {
		if sawEvent(frames, typ) {
			return true
		}
	}
	return false
}

func continueBeforeDone(frames []string) bool {
	sawContinue := false
	for _, frame := range frames {
		if !strings.Contains(frame, `"push"`) {
			continue
		}
		compact := strings.ReplaceAll(frame, " ", "")
		if strings.Contains(compact, `"type":"2"`) {
			sawContinue = true
		}
		if strings.Contains(compact, `"type":"3"`) {
			return sawContinue
		}
	}
	return false
}

func joined(frames []string) string {
	return strings.Join(frames, "\n")
}

func newPiWorld(t *testing.T, mode string) *piWorld {
	t.Helper()
	root := moduleRoot(t)
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(wd) })

	stubDir := ensurePiStub(t)
	tracePath := filepath.Join(t.TempDir(), "pi-trace.jsonl")
	setTestEnv(t, "PATH", stubDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	setTestEnv(t, "QUKA_PI_STUB_MODE", mode)
	setTestEnv(t, "QUKA_PI_STUB_TRACE", tracePath)
	setTestEnv(t, "QUKA_PI_STUB_DELTA_1", piDelta1)
	setTestEnv(t, "QUKA_PI_STUB_DELTA_2", piDelta2)
	setTestEnv(t, "QUKA_PI_STUB_PARTIAL", piPartial)
	setTestEnv(t, "QUKA_PI_STUB_TRAILING", piTrailing)
	setTestEnv(t, "QUKA_PI_STUB_FRAGMENT", piFragment)
	setTestEnv(t, "QUKA_PI_STUB_ALLOW_TOOLS", strings.Join(piAllowTools, ","))
	setTestEnv(t, "QUKA_PI_STUB_EXTRA_TOOLS", strings.Join(piForbiddenTools, ","))

	users := newHTTPUsers()
	tokens := newHTTPTokens()
	members := newHTTPMembers()
	seedPiActor(users, tokens, members, "editor", srv.RoleEditor, piSpace)
	seedPiActor(users, tokens, members, "member", srv.RoleMember, piSpace)
	seedPiActor(users, tokens, members, "viewer", srv.RoleViewer, piSpace)
	seedPiActor(users, tokens, members, "peer", srv.RoleMember, piSpace)
	seedPiActor(users, tokens, members, "outsider", "", "")

	c := &core.Core{}
	c.Plugins = &httpPlugin{appid: httpAppID, key: httpEncKey}
	provider := &sqlstore.Provider{}
	installHTTPTx(provider)
	setHTTPUnexported(provider, "stores", &sqlstore.Stores{
		UserStore:        users,
		AccessTokenStore: tokens,
		UserSpaceStore:   members,
		ChatSessionStore: idleChatStore{},
	})
	setHTTPUnexported(c, "stores", func() *sqlstore.Provider { return provider })

	w := &piWorld{t: t, tokens: tokens, tracePath: tracePath}
	mgr, err := centrifuge.NewManager(centrifuge.DefaultConfig(), &piCentrifugeAuthor{
		tokens: tokens,
		users:  users,
		spaces: members,
		chats:  idleChatStore{},
	})
	if err != nil {
		t.Fatalf("centrifuge manager: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = mgr.Shutdown(ctx)
	})
	setHTTPUnexported(c, "srv", srv.SetupSrvs(srv.ApplyCentrifuge(func() (srv.CentrifugeManager, error) {
		return mgr, nil
	})))

	engine := gin.New()
	engine.Use(func(ctx *gin.Context) { w.observe(ctx) })
	setupHttpRouter(&handler.HttpSrv{Core: c, Engine: engine})
	server := httptest.NewServer(engine)
	t.Cleanup(server.Close)
	w.srv = server
	return w
}

func seedPiActor(users *httpUsers, tokens *httpTokens, members *httpMembers, id, role, space string) {
	exp := time.Now().Add(time.Hour).Unix()
	for _, appid := range []string{httpAppID, "default"} {
		users.put(&types.User{ID: id, Appid: appid, Name: id, PlanID: "pro"})
		tokens.put(&types.AccessToken{Appid: appid, UserID: id, Token: "token-" + id, ExpiresAt: exp})
	}
	if space != "" && role != "" {
		members.put(&types.UserSpace{UserID: id, SpaceID: space, Role: role})
	}
}

var (
	piStubOnce sync.Once
	piStubDir  string
	piStubErr  error
)

func ensurePiStub(t *testing.T) string {
	t.Helper()
	root := moduleRoot(t)
	piStubOnce.Do(func() {
		dir, err := os.MkdirTemp("", "quka-pi-stub")
		if err != nil {
			piStubErr = err
			return
		}
		piStubDir = dir
		cmd := exec.Command("go", "build", "-o", filepath.Join(dir, "pi"), "./cmd/service/pi_rpc_stub")
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		if err != nil {
			piStubErr = fmt.Errorf("%w\n%s", err, out)
		}
	})
	if piStubErr != nil {
		t.Fatalf("build pi rpc stub: %v", piStubErr)
	}
	return piStubDir
}

func setTestEnv(t *testing.T, key, val string) {
	t.Helper()
	old, had := os.LookupEnv(key)
	if err := os.Setenv(key, val); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if had {
			_ = os.Setenv(key, old)
		} else {
			_ = os.Unsetenv(key)
		}
	})
}

type piCentrifugeAuthor struct {
	tokens store.AccessTokenStore
	users  store.UserStore
	spaces store.UserSpaceStore
	chats  store.ChatSessionStore
}

func (a piCentrifugeAuthor) AccessTokenStore() store.AccessTokenStore { return a.tokens }
func (a piCentrifugeAuthor) UserStore() store.UserStore               { return a.users }
func (a piCentrifugeAuthor) UserSpaceStore() store.UserSpaceStore     { return a.spaces }
func (a piCentrifugeAuthor) ChatSessionStore() store.ChatSessionStore { return a.chats }
func (a piCentrifugeAuthor) Cache() types.Cache                       { return nil }

type idleChatStore struct{}

func (idleChatStore) GetTable(...interface{}) string                  { return "chat_session" }
func (idleChatStore) Create(context.Context, types.ChatSession) error { return nil }
func (idleChatStore) UpdateSessionStatus(context.Context, string, types.ChatSessionStatus) error {
	return nil
}
func (idleChatStore) UpdateSessionTitle(context.Context, string, string) error { return nil }
func (idleChatStore) GetByUserID(context.Context, string) ([]*types.ChatSession, error) {
	return nil, nil
}
func (idleChatStore) GetChatSession(context.Context, string, string) (*types.ChatSession, error) {
	return nil, sql.ErrNoRows
}
func (idleChatStore) UpdateChatSessionLatestAccessTime(context.Context, string, string) error {
	return nil
}
func (idleChatStore) Delete(context.Context, string, string) error { return nil }
func (idleChatStore) DeleteAll(context.Context, string) error      { return nil }
func (idleChatStore) List(context.Context, string, string, uint64, uint64) ([]types.ChatSession, error) {
	return nil, nil
}
func (idleChatStore) ListBeforeTime(context.Context, time.Time, uint64, uint64) ([]types.ChatSession, error) {
	return nil, nil
}
func (idleChatStore) Total(context.Context, string, string) (int64, error) { return 0, nil }

type piClient struct {
	conn   *websocket.Conn
	mu     sync.Mutex
	seen   []string
	nextID int
}

func (w *piWorld) dial(t *testing.T, token string) *piClient {
	t.Helper()
	dialer := websocket.Dialer{
		Subprotocols:     []string{"centrifuge-json"},
		HandshakeTimeout: 2 * time.Second,
	}
	wsURL := "ws" + strings.TrimPrefix(w.srv.URL, "http") + "/api/v1/connect"
	conn, resp, err := dialer.Dial(wsURL, nil)
	if err != nil {
		body := ""
		if resp != nil && resp.Body != nil {
			raw, _ := io.ReadAll(resp.Body)
			body = string(raw)
			resp.Body.Close()
		}
		t.Fatalf("dial GET /api/v1/connect: %v body %s", err, body)
	}
	t.Cleanup(func() { _ = conn.Close() })
	client := &piClient{conn: conn, nextID: 1, seen: nil}
	go client.read()
	client.nextID = 1
	if err := conn.WriteJSON(map[string]any{
		"id": 1,
		"connect": map[string]any{
			"token":   token,
			"name":    "pi-contract-test",
			"headers": map[string]string{"x-appid": httpAppID},
		},
	}); err != nil {
		t.Fatalf("write connect: %v", err)
	}
	frame, err := client.waitID(1, 3*time.Second)
	if err != nil {
		t.Fatalf("connect did not complete (%v). frames:\n%s", err, joined(client.snapshot()))
	}
	if code := piFrameError(frame); code != 0 {
		t.Fatalf("connect rejected code %d frame %s", code, frame)
	}
	client.nextID = 2
	return client
}

func (c *piClient) subscribe(t *testing.T, channel string) subscribeResult {
	t.Helper()
	id := c.nextID
	c.nextID++
	if err := c.conn.WriteJSON(map[string]any{
		"id":        id,
		"subscribe": map[string]any{"channel": channel},
	}); err != nil {
		t.Fatalf("write subscribe: %v", err)
	}
	frame, err := c.waitID(id, 3*time.Second)
	if err != nil {
		t.Fatalf("subscribe %s produced no reply (%v). frames:\n%s", channel, err, joined(c.snapshot()))
	}
	code := piFrameError(frame)
	return subscribeResult{allowed: code == 0 && strings.Contains(frame, `"subscribe"`), code: code, raw: frame}
}

type subscribeResult struct {
	allowed bool
	code    uint32
	raw     string
}

func (c *piClient) read() {
	for {
		_, msg, err := c.conn.ReadMessage()
		if err != nil {
			return
		}
		if len(msg) == 0 || string(msg) == "{}" {
			_ = c.conn.WriteMessage(websocket.TextMessage, []byte(`{}`))
			continue
		}
		c.mu.Lock()
		c.seen = append(c.seen, string(msg))
		c.mu.Unlock()
	}
}

func (c *piClient) snapshot() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.seen))
	copy(out, c.seen)
	return out
}

func (c *piClient) waitID(id int, d time.Duration) (string, error) {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		for _, frame := range c.snapshot() {
			var probe struct {
				ID int `json:"id"`
			}
			if json.Unmarshal([]byte(frame), &probe) == nil && probe.ID == id {
				return frame, nil
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	return "", context.DeadlineExceeded
}

func (c *piClient) waitUntil(d time.Duration, ok func([]string) bool) []string {
	deadline := time.Now().Add(d)
	for {
		frames := c.snapshot()
		if ok(frames) || time.Now().After(deadline) {
			return frames
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func piFrameError(frame string) uint32 {
	var probe struct {
		Error *struct {
			Code uint32 `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(frame), &probe) != nil || probe.Error == nil {
		return 0
	}
	return probe.Error.Code
}
