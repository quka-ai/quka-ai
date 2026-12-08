package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/redis/go-redis/v9"

	"github.com/quka-ai/quka-ai/app/core"
	"github.com/quka-ai/quka-ai/app/core/srv"
	"github.com/quka-ai/quka-ai/pkg/types"
)

// Failing HTTP contracts for the reveal page API.
// A signed reveal token plus a logged-in user with PermissionView may see the
// plaintext. A bare redaction_session_id must not. The token is EncryptData of
// JSON {user_id, space_id, redaction_session_id, exp}, exp about 15 minutes
// ahead, so expiry can be proven without sleeping.

const (
	revealSecret    = "plaintext-secret-13800138000"
	revealAPIPrefix = "/api/v1/redaction/reveal/"
	revealTokenTTL  = 15 * time.Minute
	revealToolName  = "request_sensitive_reveal"
)

func TestRevealHTTP_UnauthenticatedIsRejected(t *testing.T) {
	w := newHTTPWorld(t)
	rec := revealGET(t, w, "", revealAPIPrefix+"not-a-real-token")
	if !unauthenticated(rec.Code) {
		t.Fatalf("unauthenticated reveal status %d, want 401 or a login redirect. body: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), revealSecret) {
		t.Fatal("unauthenticated reveal body contained plaintext")
	}
}

func TestRevealHTTP_GuessingSessionIDDoesNotExposePlaintext(t *testing.T) {
	w := newHTTPWorld(t)
	w.seedKnowledge("k-guess", "viewer", types.DEFAULT_RESOURCE, "电话 $hidden["+revealSecret+"]", 0)
	const guessed = "guessed-redaction-session"
	for _, path := range []string{
		revealAPIPrefix + guessed,
		"/api/v1/redaction/session/" + guessed,
		"/r/" + guessed,
	} {
		t.Run(path, func(t *testing.T) {
			for _, token := range []string{"", "token-viewer"} {
				rec := revealGET(t, w, token, path)
				if rec.Code != http.StatusForbidden && rec.Code != http.StatusNotFound {
					t.Fatalf("%s with token %q status %d, want 403 or 404. body: %s", path, token, rec.Code, rec.Body.String())
				}
				if strings.Contains(rec.Body.String(), revealSecret) {
					t.Fatalf("%s exposed plaintext", path)
				}
			}
		})
	}
}

func TestRevealHTTP_LoggedInTokenShowsPlaintext(t *testing.T) {
	w := newHTTPWorld(t)
	attachMiniRedis(t, w.core)
	w.seedKnowledge("k-http-reveal", "viewer", types.DEFAULT_RESOURCE, "电话 $hidden["+revealSecret+"]", 0)
	session := mcpSession(t, w, "token-viewer", httpSpace)
	view := mustMCPTool(t, session, "get_knowledge", map[string]any{"id": "k-http-reveal"})
	content := mcpString(t, view, "content")
	if strings.Contains(stripHiddenRefs(content), revealSecret) {
		t.Fatalf("MCP get still returned plaintext, so no reveal token can be issued: %s", content)
	}
	refs := hiddenRefs(content)
	if len(refs) != 1 {
		t.Fatalf("MCP get refs = %#v, want one", refs)
	}
	sessionID := mcpString(t, view, "redaction_session_id")
	revealed := mustMCPTool(t, session, revealToolName, map[string]any{
		"redaction_session_id": sessionID,
		"final_text":           "请查看 $hidden[ref:" + refs[0] + "]",
	})
	if mcpString(t, revealed, "status") != "reveal_available" {
		t.Fatalf("status = %#v, want reveal_available", revealed["status"])
	}
	rawURL := mcpString(t, revealed, "url")
	token := revealCredential(rawURL)
	if token == "" || token == sessionID {
		t.Fatalf("reveal url %q did not carry a signed token distinct from the session id", rawURL)
	}
	payload := decryptRevealToken(t, w, token)
	if payload["user_id"] != "viewer" || payload["space_id"] != httpSpace || payload["redaction_session_id"] != sessionID {
		t.Fatalf("reveal token payload = %#v, want user_id viewer, space_id %s, redaction_session_id %s", payload, httpSpace, sessionID)
	}
	exp := expUnix(t, payload["exp"])
	until := time.Until(time.Unix(exp, 0))
	if until < 13*time.Minute || until > 16*time.Minute {
		t.Fatalf("reveal token exp is %s from now, want 15m", until.Round(time.Second))
	}

	t.Run("unauthenticated", func(t *testing.T) {
		rec := revealGET(t, w, "", revealAPIPrefix+token)
		if !unauthenticated(rec.Code) {
			t.Fatalf("status %d, want 401 or a login redirect. body: %s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), revealSecret) {
			t.Fatal("unauthenticated reveal showed plaintext")
		}
	})

	t.Run("other_user_with_view", func(t *testing.T) {
		rec := revealGET(t, w, "token-chief", revealAPIPrefix+token)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("chief status %d, want 403. body: %s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), revealSecret) {
			t.Fatal("another member with PermissionView saw the plaintext")
		}
	})

	t.Run("owner_without_view", func(t *testing.T) {
		w.members.setRole("viewer", httpSpace, srv.RoleMember)
		t.Cleanup(func() { w.members.setRole("viewer", httpSpace, srv.RoleViewer) })
		rec := revealGET(t, w, "token-viewer", revealAPIPrefix+token)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("member status %d, want 403 without PermissionView. body: %s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), revealSecret) {
			t.Fatal("a member without PermissionView saw the plaintext")
		}
	})

	t.Run("owner_with_view", func(t *testing.T) {
		w.members.setRole("viewer", httpSpace, srv.RoleViewer)
		rec := revealGET(t, w, "token-viewer", revealAPIPrefix+token)
		if rec.Code != http.StatusOK {
			t.Fatalf("owner status %d, want 200. body: %s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), revealSecret) {
			t.Fatalf("logged-in owner with PermissionView did not see the plaintext: %s", rec.Body.String())
		}
	})

	t.Run("tampered_token", func(t *testing.T) {
		rec := revealGET(t, w, "token-viewer", revealAPIPrefix+tamperToken(token))
		if rec.Code != http.StatusForbidden && rec.Code != http.StatusUnauthorized {
			t.Fatalf("tampered token status %d, want 401 or 403. body: %s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), revealSecret) {
			t.Fatal("tampered token showed plaintext")
		}
	})

	t.Run("expired_token", func(t *testing.T) {
		expired := resealRevealToken(t, w, payload, time.Now().Add(-time.Minute).Unix())
		rec := revealGET(t, w, "token-viewer", revealAPIPrefix+expired)
		if rec.Code != http.StatusForbidden && rec.Code != http.StatusGone {
			t.Fatalf("expired token status %d, want 403 or 410. body: %s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), revealSecret) {
			t.Fatal("expired token showed plaintext")
		}
	})

	t.Run("other_space", func(t *testing.T) {
		moved := map[string]any{}
		for key, value := range payload {
			moved[key] = value
		}
		moved["space_id"] = "space-other"
		rec := revealGET(t, w, "token-viewer", revealAPIPrefix+resealRevealToken(t, w, moved, exp))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("other space status %d, want 403. body: %s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), revealSecret) {
			t.Fatal("a token rebound to another space showed plaintext")
		}
	})

	t.Run("bare_session_id", func(t *testing.T) {
		for _, path := range []string{revealAPIPrefix + sessionID, "/r/" + sessionID} {
			rec := revealGET(t, w, "token-viewer", path)
			if rec.Code != http.StatusForbidden && rec.Code != http.StatusNotFound {
				t.Fatalf("%s status %d, want 403 or 404. body: %s", path, rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), revealSecret) {
				t.Fatalf("bare session path %s exposed plaintext", path)
			}
		}
	})
}

func (s *httpMembers) setRole(userID, spaceID, role string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.rows[userID+"\x00"+spaceID]
	if row == nil {
		return
	}
	row.Role = role
}

func attachMiniRedis(t *testing.T, c *core.Core) *miniredis.Miniredis {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	setHTTPUnexported(c, "redisClient", client)
	return mr
}

func revealGET(t *testing.T, w *httpWorld, accessToken, path string) *httptest.ResponseRecorder {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, w.srv.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if accessToken != "" {
		req.Header.Set("X-Access-Token", accessToken)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	rec := httptest.NewRecorder()
	rec.Code = resp.StatusCode
	_, _ = rec.Body.Write(body)
	return rec
}

func unauthenticated(code int) bool {
	switch code {
	case http.StatusUnauthorized, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect:
		return true
	default:
		return false
	}
}

func mcpSession(t *testing.T, w *httpWorld, token, spaceID string) *mcp.ClientSession {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	header := make(http.Header)
	header.Set("Authorization", "Bearer "+token)
	header.Set("X-Space-ID", spaceID)
	client := mcp.NewClient(&mcp.Implementation{Name: "quka-reveal-contract", Version: "v0"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   w.srv.URL + "/api/v1/mcp",
		HTTPClient: &http.Client{Transport: headerRoundTripper{header: header}},
		MaxRetries: -1,
	}, nil)
	if err != nil {
		t.Fatalf("mcp connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

type headerRoundTripper struct {
	header http.Header
}

func (h headerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	for key, values := range h.header {
		req.Header.Del(key)
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}
	return http.DefaultTransport.RoundTrip(req)
}

func mustMCPTool(t *testing.T, session *mcp.ClientSession, name string, args any) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if res == nil || res.IsError || res.StructuredContent == nil {
		t.Fatalf("%s failed: %s", name, mcpText(res))
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("%s structured content: %s", name, raw)
	}
	return payload
}

func mcpText(res *mcp.CallToolResult) string {
	if res == nil {
		return ""
	}
	var b strings.Builder
	for _, content := range res.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			b.WriteString(text.Text)
		}
	}
	if res.StructuredContent != nil {
		raw, _ := json.Marshal(res.StructuredContent)
		b.Write(raw)
	}
	return b.String()
}

func mcpString(t *testing.T, payload map[string]any, key string) string {
	t.Helper()
	value, _ := payload[key].(string)
	if strings.TrimSpace(value) == "" {
		t.Fatalf("structured %s = %#v, want a non-empty string", key, payload[key])
	}
	return value
}

func hiddenRefs(content string) []string {
	const marker = "$hidden[ref:"
	var out []string
	rest := content
	for {
		i := strings.Index(rest, marker)
		if i < 0 {
			return out
		}
		rest = rest[i+len(marker):]
		j := strings.IndexByte(rest, ']')
		if j < 0 {
			return out
		}
		out = append(out, rest[:j])
		rest = rest[j+1:]
	}
}

func stripHiddenRefs(content string) string {
	for _, ref := range hiddenRefs(content) {
		content = strings.ReplaceAll(content, "$hidden[ref:"+ref+"]", "")
	}
	return content
}

func revealCredential(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return lastSegment(raw)
	}
	if token := parsed.Query().Get("token"); token != "" {
		return token
	}
	return lastSegment(parsed.Path)
}

func lastSegment(raw string) string {
	raw = strings.TrimSpace(raw)
	if i := strings.Index(raw, "?"); i >= 0 {
		raw = raw[:i]
	}
	raw = strings.Trim(raw, "/")
	if i := strings.LastIndex(raw, "/"); i >= 0 {
		return raw[i+1:]
	}
	return raw
}

func decryptRevealToken(t *testing.T, w *httpWorld, token string) map[string]any {
	t.Helper()
	plain, err := w.core.DecryptData([]byte(token))
	if err != nil {
		t.Fatalf("reveal token is not EncryptData ciphertext: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(plain, &payload); err != nil {
		t.Fatalf("reveal token plaintext is not JSON: %s", plain)
	}
	for _, key := range []string{"user_id", "space_id", "redaction_session_id", "exp"} {
		if _, ok := payload[key]; !ok {
			t.Fatalf("reveal token JSON missing %s: %s", key, plain)
		}
	}
	return payload
}

func resealRevealToken(t *testing.T, w *httpWorld, payload map[string]any, exp int64) string {
	t.Helper()
	cloned := map[string]any{}
	for key, value := range payload {
		cloned[key] = value
	}
	cloned["exp"] = exp
	raw, err := json.Marshal(cloned)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := w.core.EncryptData(raw)
	if err != nil {
		t.Fatal(err)
	}
	return string(sealed)
}

func expUnix(t *testing.T, value any) int64 {
	t.Helper()
	switch typed := value.(type) {
	case float64:
		exp := int64(typed)
		if exp > 1_000_000_000_000 {
			exp /= 1000
		}
		return exp
	default:
		t.Fatalf("exp = %#v, want a unix timestamp", value)
	}
	return 0
}

func tamperToken(token string) string {
	if token == "" {
		return "x"
	}
	last := token[len(token)-1]
	if last == 'a' {
		last = 'b'
	} else {
		last = 'a'
	}
	return token[:len(token)-1] + string(last)
}
