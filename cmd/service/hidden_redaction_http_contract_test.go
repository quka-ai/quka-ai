package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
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
	"github.com/quka-ai/quka-ai/pkg/mcp/redact"
	"github.com/quka-ai/quka-ai/pkg/types"
	"github.com/quka-ai/quka-ai/pkg/utils"
)

// Failing HTTP contracts for the reveal page API.
// A signed reveal token plus a logged-in user with PermissionView may see the
// plaintext. A bare redaction_session_id must not. The token is EncryptData of
// JSON {user_id, space_id, redaction_session_id, exp}, exp about 15 minutes
// ahead, so expiry can be proven without sleeping.

const (
	revealSecret    = "plaintext-secret-13800138000"
	revealSecretAlt = "plaintext-secret-13900139000"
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
	mr, _ := attachMiniRedisClient(t, c)
	return mr
}

func attachMiniRedisClient(t *testing.T, c *core.Core) (*miniredis.Miniredis, *redis.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	setHTTPUnexported(c, "redisClient", client)
	return mr, client
}

func revealGET(t *testing.T, w *httpWorld, accessToken, path string) *httptest.ResponseRecorder {
	t.Helper()
	return revealGETLogin(t, w, revealLoginHeaders{accessToken: accessToken}, path)
}

// revealLoginHeaders names the two login credentials the generic
// middleware.Authorization accepts, in its order: X-Access-Token first, then
// X-Authorization. An empty value means the header is not sent.
type revealLoginHeaders struct {
	accessToken string
	authToken   string
}

func revealGETLogin(t *testing.T, w *httpWorld, login revealLoginHeaders, path string) *httptest.ResponseRecorder {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, w.srv.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if login.accessToken != "" {
		req.Header.Set("X-Access-Token", login.accessToken)
	}
	if login.authToken != "" {
		req.Header.Set("X-Authorization", login.authToken)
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

// Reveal login-header contracts, supplementary plan §4.4 / §8.1 (S1–S8).
// The reveal route stays outside the login group so a bare session id is 404.
// Inside the handler, after the bare-session check, the login credential is
// resolved in the same order as middleware.Authorization:
//   1. X-Access-Token present -> ParseAccessToken; an invalid or expired value
//      is 401 and does NOT fall back to X-Authorization.
//   2. X-Access-Token absent -> X-Authorization present -> ParseAuthToken
//      (email/password login token kept in cache under user:token:{md5}).
//   3. Neither -> 401.
// Everything after the login step (reveal token, user match, exp, space
// PermissionView, mapping) is unchanged.
// On head 1f7fa51d the handler reads only X-Access-Token, so S1, S5, S6 and
// the expired half of S8 are expected to fail with 401.

type revealIssued struct {
	token     string
	sessionID string
	payload   map[string]any
}

// issueRevealForViewer seeds a $hidden knowledge for viewer, reads it through
// MCP get_knowledge and asks request_sensitive_reveal for a signed reveal url.
func issueRevealForViewer(t *testing.T, w *httpWorld, knowledgeID string) revealIssued {
	t.Helper()
	w.seedKnowledge(knowledgeID, "viewer", types.DEFAULT_RESOURCE, "电话 $hidden["+revealSecret+"]", 0)
	session := mcpSession(t, w, "token-viewer", httpSpace)
	view := mustMCPTool(t, session, "get_knowledge", map[string]any{"id": knowledgeID})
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
	token := revealCredential(mcpString(t, revealed, "url"))
	if token == "" || token == sessionID {
		t.Fatalf("reveal url did not carry a signed token distinct from the session id %s", sessionID)
	}
	return revealIssued{token: token, sessionID: sessionID, payload: decryptRevealToken(t, w, token)}
}

// seedLoginToken stores an email/password login token the way the login flow
// does, so middleware.ParseAuthToken accepts it from X-Authorization.
func seedLoginToken(t *testing.T, w *httpWorld, loginToken, userID string) {
	t.Helper()
	raw, err := json.Marshal(types.UserTokenMeta{UserID: userID, Appid: httpAppID, ExpireAt: time.Now().Add(time.Hour).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.core.Cache().SetEx(context.Background(), "user:token:"+utils.MD5(loginToken), string(raw), 7*24*time.Hour); err != nil {
		t.Fatal(err)
	}
}

func revealContent(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var envelope struct {
		Data struct {
			Content string `json:"content"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("reveal body is not the response envelope: %s", rec.Body.String())
	}
	return envelope.Data.Content
}

func assertNoRevealPlaintext(t *testing.T, label string, rec *httptest.ResponseRecorder) {
	t.Helper()
	if strings.Contains(rec.Body.String(), revealSecret) {
		t.Fatalf("%s: reveal body exposed plaintext: %s", label, rec.Body.String())
	}
}

func TestRevealLoginHeaders_S1_AuthHeaderOnlyOwnerWithViewSeesPlaintext(t *testing.T) {
	w := newHTTPWorld(t)
	attachMiniRedis(t, w.core)
	issued := issueRevealForViewer(t, w, "k-s1")
	seedLoginToken(t, w, "login-viewer", "viewer")

	rec := revealGETLogin(t, w, revealLoginHeaders{authToken: "login-viewer"}, revealAPIPrefix+issued.token)
	if rec.Code != http.StatusOK {
		t.Fatalf("S1 only X-Authorization (owner, view) status %d, want 200. body: %s", rec.Code, rec.Body.String())
	}
	want := "请查看 " + revealSecret
	if got := revealContent(t, rec); got != want {
		t.Fatalf("S1 data.content = %q, want restored final_text %q. body: %s", got, want, rec.Body.String())
	}
}

func TestRevealLoginHeaders_S2_AccessTokenOnlyOwnerWithViewSeesPlaintext(t *testing.T) {
	w := newHTTPWorld(t)
	attachMiniRedis(t, w.core)
	issued := issueRevealForViewer(t, w, "k-s2")

	rec := revealGETLogin(t, w, revealLoginHeaders{accessToken: "token-viewer"}, revealAPIPrefix+issued.token)
	if rec.Code != http.StatusOK {
		t.Fatalf("S2 only X-Access-Token (owner, view) status %d, want 200. body: %s", rec.Code, rec.Body.String())
	}
	want := "请查看 " + revealSecret
	if got := revealContent(t, rec); got != want {
		t.Fatalf("S2 data.content = %q, want restored final_text %q. body: %s", got, want, rec.Body.String())
	}
}

func TestRevealLoginHeaders_S3_NoLoginHeaderIsUnauthorized(t *testing.T) {
	w := newHTTPWorld(t)
	attachMiniRedis(t, w.core)
	issued := issueRevealForViewer(t, w, "k-s3")

	rec := revealGETLogin(t, w, revealLoginHeaders{}, revealAPIPrefix+issued.token)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("S3 no login header status %d, want 401. body: %s", rec.Code, rec.Body.String())
	}
	assertNoRevealPlaintext(t, "S3", rec)
}

func TestRevealLoginHeaders_S4_BareSessionWithoutLoginIsNotUnauthorized(t *testing.T) {
	w := newHTTPWorld(t)
	attachMiniRedis(t, w.core)
	issued := issueRevealForViewer(t, w, "k-s4")
	if !redact.IsBareSessionCredential(issued.sessionID) {
		t.Fatalf("issued redaction_session_id %q is not treated as a bare session credential", issued.sessionID)
	}

	rec := revealGETLogin(t, w, revealLoginHeaders{}, revealAPIPrefix+issued.sessionID)
	if rec.Code != http.StatusNotFound && rec.Code != http.StatusForbidden {
		t.Fatalf("S4 bare session id without login headers status %d, want 404 or 403 (never 401). body: %s", rec.Code, rec.Body.String())
	}
	assertNoRevealPlaintext(t, "S4", rec)
}

func TestRevealLoginHeaders_S5_AuthHeaderOtherUserWithViewIsForbidden(t *testing.T) {
	w := newHTTPWorld(t)
	attachMiniRedis(t, w.core)
	issued := issueRevealForViewer(t, w, "k-s5")
	seedLoginToken(t, w, "login-chief", "chief")

	rec := revealGETLogin(t, w, revealLoginHeaders{authToken: "login-chief"}, revealAPIPrefix+issued.token)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("S5 only X-Authorization (another user with view) status %d, want 403. body: %s", rec.Code, rec.Body.String())
	}
	assertNoRevealPlaintext(t, "S5", rec)
}

func TestRevealLoginHeaders_S6_AuthHeaderOwnerWithoutViewIsForbidden(t *testing.T) {
	w := newHTTPWorld(t)
	attachMiniRedis(t, w.core)
	issued := issueRevealForViewer(t, w, "k-s6")
	seedLoginToken(t, w, "login-viewer", "viewer")
	w.members.setRole("viewer", httpSpace, srv.RoleMember)

	rec := revealGETLogin(t, w, revealLoginHeaders{authToken: "login-viewer"}, revealAPIPrefix+issued.token)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("S6 only X-Authorization (owner, no view) status %d, want 403. body: %s", rec.Code, rec.Body.String())
	}
	assertNoRevealPlaintext(t, "S6", rec)
}

func TestRevealLoginHeaders_S7_InvalidAccessTokenDoesNotFallBackToAuthHeader(t *testing.T) {
	w := newHTTPWorld(t)
	attachMiniRedis(t, w.core)
	issued := issueRevealForViewer(t, w, "k-s7")
	seedLoginToken(t, w, "login-viewer", "viewer")
	tokens, ok := w.core.Store().AccessTokenStore().(*httpTokens)
	if !ok {
		t.Fatal("access token store is not the contract fake")
	}
	tokens.put(&types.AccessToken{Appid: httpAppID, UserID: "viewer", Token: "token-viewer-expired", ExpiresAt: time.Now().Add(-time.Hour).Unix()})

	for _, access := range []string{"token-does-not-exist", "token-viewer-expired"} {
		t.Run(access, func(t *testing.T) {
			rec := revealGETLogin(t, w, revealLoginHeaders{accessToken: access, authToken: "login-viewer"}, revealAPIPrefix+issued.token)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("S7 X-Access-Token %q + valid X-Authorization status %d, want 401 without fallback. body: %s", access, rec.Code, rec.Body.String())
			}
			assertNoRevealPlaintext(t, "S7", rec)
		})
	}
}

func TestRevealLoginHeaders_S8_AuthHeaderExpiredOrTamperedRevealToken(t *testing.T) {
	w := newHTTPWorld(t)
	attachMiniRedis(t, w.core)
	issued := issueRevealForViewer(t, w, "k-s8")
	seedLoginToken(t, w, "login-viewer", "viewer")
	login := revealLoginHeaders{authToken: "login-viewer"}

	t.Run("expired", func(t *testing.T) {
		expired := resealRevealToken(t, w, issued.payload, time.Now().Add(-time.Minute).Unix())
		rec := revealGETLogin(t, w, login, revealAPIPrefix+expired)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("S8 only X-Authorization, expired reveal token status %d, want 403. body: %s", rec.Code, rec.Body.String())
		}
		assertNoRevealPlaintext(t, "S8 expired", rec)
	})

	t.Run("tampered", func(t *testing.T) {
		rec := revealGETLogin(t, w, login, revealAPIPrefix+tamperToken(issued.token))
		if rec.Code != http.StatusForbidden && rec.Code != http.StatusUnauthorized {
			t.Fatalf("S8 only X-Authorization, tampered reveal token status %d, want 401 or 403. body: %s", rec.Code, rec.Body.String())
		}
		assertNoRevealPlaintext(t, "S8 tampered", rec)
	})
}


// ---------------------------------------------------------------------------
// F1–F11: restore final_text with session secrets put back (plan 2026-12-16).
// Reading A: reveal content equals final_text after replacing this session's
// $hidden[ref:…] with the secret itself (no $hidden shell). Assert full
// equality, not merely that content contains a secret.
// ---------------------------------------------------------------------------

const revealSessionKeyPrefix = "quka:redact:sess:"

// failSetOnWriteHook makes Redis SET-family commands fail so Decide cannot
// persist final_text. GET still works. On develop before the fix, Decide never
// writes, so the tool still returns a URL — this case must fail until the fix.
type failSetOnWriteHook struct{}

func (failSetOnWriteHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (failSetOnWriteHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		switch strings.ToLower(cmd.Name()) {
		case "set", "setex", "setnx", "psetex":
			return errors.New("injected redis set failure")
		default:
			return next(ctx, cmd)
		}
	}
}

func (failSetOnWriteHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		for _, cmd := range cmds {
			switch strings.ToLower(cmd.Name()) {
			case "set", "setex", "setnx", "psetex":
				return errors.New("injected redis set failure")
			}
		}
		return next(ctx, cmds)
	}
}

type preparedReveal struct {
	mr        *miniredis.Miniredis
	client    *redis.Client
	session   *mcp.ClientSession
	sessionID string
	refs      []string
	content   string
}

func prepareRedactedKnowledge(t *testing.T, w *httpWorld, knowledgeID, authored string) preparedReveal {
	t.Helper()
	mr, client := attachMiniRedisClient(t, w.core)
	w.seedKnowledge(knowledgeID, "viewer", types.DEFAULT_RESOURCE, authored, 0)
	session := mcpSession(t, w, "token-viewer", httpSpace)
	view := mustMCPTool(t, session, "get_knowledge", map[string]any{"id": knowledgeID})
	content := mcpString(t, view, "content")
	if strings.Contains(stripHiddenRefs(content), revealSecret) || strings.Contains(stripHiddenRefs(content), revealSecretAlt) {
		t.Fatalf("MCP get still returned plaintext: %s", content)
	}
	refs := hiddenRefs(content)
	if len(refs) == 0 {
		t.Fatalf("MCP get produced no refs: %s", content)
	}
	sessionID := mcpString(t, view, "redaction_session_id")
	return preparedReveal{mr: mr, client: client, session: session, sessionID: sessionID, refs: refs, content: content}
}

func issueRevealURL(t *testing.T, p preparedReveal, finalText string) string {
	t.Helper()
	revealed := mustMCPTool(t, p.session, revealToolName, map[string]any{
		"redaction_session_id": p.sessionID,
		"final_text":           finalText,
	})
	if mcpString(t, revealed, "status") != "reveal_available" {
		t.Fatalf("status = %#v, want reveal_available", revealed["status"])
	}
	token := revealCredential(mcpString(t, revealed, "url"))
	if token == "" || token == p.sessionID {
		t.Fatalf("reveal url did not carry a signed token distinct from session id %s", p.sessionID)
	}
	return token
}

func assertRevealEquals(t *testing.T, label string, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("%s status %d, want 200. body: %s", label, rec.Code, rec.Body.String())
	}
	got := revealContent(t, rec)
	if got != want {
		t.Fatalf("%s data.content = %q, want %q (full restored final_text). body: %s", label, got, want, rec.Body.String())
	}
	if strings.Contains(got, "$hidden[") {
		t.Fatalf("%s restored content still has a $hidden shell: %q", label, got)
	}
}

func redisMappingTTL(t *testing.T, w *httpWorld, sessionID string) time.Duration {
	t.Helper()
	ttl, err := w.core.Redis().TTL(context.Background(), revealSessionKeyPrefix+sessionID).Result()
	if err != nil {
		t.Fatalf("TTL: %v", err)
	}
	return ttl
}

func redisValuesContainPlain(t *testing.T, w *httpWorld, mr *miniredis.Miniredis, secret string) bool {
	t.Helper()
	ctx := context.Background()
	for _, key := range mr.Keys() {
		value, err := w.core.Redis().Get(ctx, key).Result()
		if err != nil {
			continue
		}
		if strings.Contains(value, secret) {
			return true
		}
	}
	return false
}

func callMCPToolRaw(t *testing.T, session *mcp.ClientSession, name string, args any) (*mcp.CallToolResult, error, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	return res, err, mcpText(res)
}

// F1: reveal content equals final_text with this session's refs replaced by secrets.
func TestRevealFinalText_F1_RestoredEqualsFinalText(t *testing.T) {
	w := newHTTPWorld(t)
	p := prepareRedactedKnowledge(t, w, "k-f1", "电话 $hidden["+revealSecret+"]，请保密")
	if len(p.refs) != 1 {
		t.Fatalf("refs = %#v, want one", p.refs)
	}
	finalText := "答复如下：电话 $hidden[ref:" + p.refs[0] + "]，请保密"
	token := issueRevealURL(t, p, finalText)
	rec := revealGET(t, w, "token-viewer", revealAPIPrefix+token)
	assertRevealEquals(t, "F1", rec, "答复如下：电话 "+revealSecret+"，请保密")
}

// F2: uncited secrets from the same session must not appear.
func TestRevealFinalText_F2_UncitedSecretNotAppended(t *testing.T) {
	w := newHTTPWorld(t)
	p := prepareRedactedKnowledge(t, w, "k-f2", "电话 $hidden["+revealSecret+"]，邮箱 $hidden["+revealSecretAlt+"]")
	if len(p.refs) != 2 {
		t.Fatalf("refs = %#v, want two", p.refs)
	}
	// First ref in outbound text is the phone; second is the email.
	finalText := "只用电话 $hidden[ref:" + p.refs[0] + "]"
	token := issueRevealURL(t, p, finalText)
	rec := revealGET(t, w, "token-viewer", revealAPIPrefix+token)
	want := "只用电话 " + revealSecret
	assertRevealEquals(t, "F2", rec, want)
	if strings.Contains(revealContent(t, rec), revealSecretAlt) {
		t.Fatalf("F2 exposed the uncited secret %q: %s", revealSecretAlt, rec.Body.String())
	}
}

// F3: refs from another session stay as $hidden[ref:…] .
func TestRevealFinalText_F3_ForeignRefLeftIntact(t *testing.T) {
	w := newHTTPWorld(t)
	a := prepareRedactedKnowledge(t, w, "k-f3a", "本会话 $hidden["+revealSecret+"]")
	// Second knowledge reuses the same redis world.
	w.seedKnowledge("k-f3b", "viewer", types.DEFAULT_RESOURCE, "外会话 $hidden["+revealSecretAlt+"]", 0)
	viewB := mustMCPTool(t, a.session, "get_knowledge", map[string]any{"id": "k-f3b"})
	refsB := hiddenRefs(mcpString(t, viewB, "content"))
	if len(a.refs) != 1 || len(refsB) != 1 {
		t.Fatalf("refs A=%#v B=%#v", a.refs, refsB)
	}
	finalText := "本会话 $hidden[ref:" + a.refs[0] + "] 外会话 $hidden[ref:" + refsB[0] + "]"
	token := issueRevealURL(t, a, finalText)
	rec := revealGET(t, w, "token-viewer", revealAPIPrefix+token)
	want := "本会话 " + revealSecret + " 外会话 $hidden[ref:" + refsB[0] + "]"
	if rec.Code != http.StatusOK {
		t.Fatalf("F3 status %d, want 200. body: %s", rec.Code, rec.Body.String())
	}
	got := revealContent(t, rec)
	if got != want {
		t.Fatalf("F3 data.content = %q, want %q. body: %s", got, want, rec.Body.String())
	}
	if strings.Contains(got, revealSecretAlt) {
		t.Fatalf("F3 restored a foreign-session secret: %s", got)
	}
}

// F4: the same ref appearing twice is replaced twice.
func TestRevealFinalText_F4_SameRefReplacedTwice(t *testing.T) {
	w := newHTTPWorld(t)
	p := prepareRedactedKnowledge(t, w, "k-f4", "标记 $hidden["+revealSecret+"]")
	finalText := "A $hidden[ref:" + p.refs[0] + "] 与 B $hidden[ref:" + p.refs[0] + "]"
	token := issueRevealURL(t, p, finalText)
	rec := revealGET(t, w, "token-viewer", revealAPIPrefix+token)
	assertRevealEquals(t, "F4", rec, "A "+revealSecret+" 与 B "+revealSecret)
}

// F5: a later hit overwrites the saved final_text; old links show the latest.
func TestRevealFinalText_F5_LatestFinalTextWins(t *testing.T) {
	w := newHTTPWorld(t)
	p := prepareRedactedKnowledge(t, w, "k-f5", "电话 $hidden["+revealSecret+"]")
	first := "第一次：电话 $hidden[ref:" + p.refs[0] + "]"
	token1 := issueRevealURL(t, p, first)
	second := "第二次更新：号码是 $hidden[ref:" + p.refs[0] + "] 结束"
	_ = issueRevealURL(t, p, second)

	rec := revealGET(t, w, "token-viewer", revealAPIPrefix+token1)
	assertRevealEquals(t, "F5", rec, "第二次更新：号码是 "+revealSecret+" 结束")
}

// F6: a pre-fix session payload without final_text cannot be opened; no secret list.
func TestRevealFinalText_F6_LegacySessionWithoutFinalTextIsClosed(t *testing.T) {
	w := newHTTPWorld(t)
	p := prepareRedactedKnowledge(t, w, "k-f6", "电话 $hidden["+revealSecret+"]")
	// Sign a reveal token without going through Decide, so no final_text is saved
	// even after the fix. Current develop also has no final_text field.
	token, err := redact.SignRevealToken(w.core, "viewer", httpSpace, p.sessionID, time.Now().Add(revealTokenTTL))
	if err != nil {
		t.Fatalf("SignRevealToken: %v", err)
	}
	rec := revealGET(t, w, "token-viewer", revealAPIPrefix+token)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("F6 status %d, want 403 for a session without saved final_text. body: %s", rec.Code, rec.Body.String())
	}
	assertNoRevealPlaintext(t, "F6", rec)
	if strings.Contains(rec.Body.String(), revealSecret) {
		t.Fatalf("F6 must not fall back to joining secrets. body: %s", rec.Body.String())
	}
}

// F7: saving final_text keeps the remaining mapping TTL; redis stays EncryptData.
func TestRevealFinalText_F7_SaveKeepsTTLAndCiphertext(t *testing.T) {
	w := newHTTPWorld(t)
	p := prepareRedactedKnowledge(t, w, "k-f7", "电话 $hidden["+revealSecret+"]")
	p.mr.FastForward(2 * time.Hour)
	before := redisMappingTTL(t, w, p.sessionID)
	if before > 23*time.Hour || before <= 0 {
		t.Fatalf("precondition TTL after fast-forward = %s, want under 23h", before)
	}
	_ = issueRevealURL(t, p, "答复 $hidden[ref:"+p.refs[0]+"]")
	after := redisMappingTTL(t, w, p.sessionID)
	if after > 23*time.Hour {
		t.Fatalf("F7 mapping TTL refreshed to %s; saving final_text must keep the remaining TTL", after)
	}
	skew := after - before
	if skew > time.Minute || skew < -time.Minute {
		t.Fatalf("F7 TTL moved from %s to %s; expected to keep remaining TTL", before, after)
	}
	if redisValuesContainPlain(t, w, p.mr, revealSecret) {
		t.Fatal("F7 redis stored plaintext secret; EncryptData ciphertext is required")
	}
}

// F8: if persisting final_text fails, no reveal URL is issued.
// The injected hook only fails SET / SETEX / SETNX / PSETEX (including those
// inside a pipeline). A fix that writes through another command name (for
// example a Lua EVAL script) would not be caught by this injection.
func TestRevealFinalText_F8_SaveFailureOmitsURL(t *testing.T) {
	w := newHTTPWorld(t)
	p := prepareRedactedKnowledge(t, w, "k-f8", "电话 $hidden["+revealSecret+"]")
	p.client.AddHook(failSetOnWriteHook{})

	res, err, blob := callMCPToolRaw(t, p.session, revealToolName, map[string]any{
		"redaction_session_id": p.sessionID,
		"final_text":           "答复 $hidden[ref:" + p.refs[0] + "]",
	})
	if strings.Contains(blob, revealSecret) {
		t.Fatalf("F8 response leaked plaintext: %s", blob)
	}
	if err == nil && res != nil && !res.IsError && res.StructuredContent != nil {
		raw, _ := json.Marshal(res.StructuredContent)
		var payload map[string]any
		_ = json.Unmarshal(raw, &payload)
		status, _ := payload["status"].(string)
		url, _ := payload["url"].(string)
		if status == "reveal_available" || strings.TrimSpace(url) != "" {
			t.Fatalf("F8 still issued a reveal URL after save failure. status=%#v url=%q body=%s", status, url, blob)
		}
	}
}

// F9: auth / permission / token failures keep prior status codes and never leak.
func TestRevealFinalText_F9_FailuresLeakNeitherSecretNorFinalText(t *testing.T) {
	w := newHTTPWorld(t)
	p := prepareRedactedKnowledge(t, w, "k-f9", "电话 $hidden["+revealSecret+"]")
	marker := "唯一正文标记-F9-" + revealSecret
	finalText := marker + " $hidden[ref:" + p.refs[0] + "]"
	token := issueRevealURL(t, p, finalText)
	seedLoginToken(t, w, "login-viewer", "viewer")

	cases := []struct {
		name   string
		login  revealLoginHeaders
		path   string
		want   int
		wantIn []int
	}{
		{"no_login", revealLoginHeaders{}, revealAPIPrefix + token, http.StatusUnauthorized, nil},
		{"other_user", revealLoginHeaders{accessToken: "token-chief"}, revealAPIPrefix + token, http.StatusForbidden, nil},
		{"bare_session", revealLoginHeaders{accessToken: "token-viewer"}, revealAPIPrefix + p.sessionID, 0, []int{http.StatusForbidden, http.StatusNotFound}},
		{"tampered", revealLoginHeaders{accessToken: "token-viewer"}, revealAPIPrefix + tamperToken(token), 0, []int{http.StatusForbidden, http.StatusUnauthorized}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "other_user" {
				// chief already has view on httpSpace
			}
			if tc.name == "owner_no_view" {
				w.members.setRole("viewer", httpSpace, srv.RoleMember)
				t.Cleanup(func() { w.members.setRole("viewer", httpSpace, srv.RoleViewer) })
			}
			rec := revealGETLogin(t, w, tc.login, tc.path)
			if tc.want != 0 && rec.Code != tc.want {
				t.Fatalf("F9 %s status %d, want %d. body: %s", tc.name, rec.Code, tc.want, rec.Body.String())
			}
			if tc.want == 0 {
				ok := false
				for _, code := range tc.wantIn {
					if rec.Code == code {
						ok = true
						break
					}
				}
				if !ok {
					t.Fatalf("F9 %s status %d, want one of %v. body: %s", tc.name, rec.Code, tc.wantIn, rec.Body.String())
				}
			}
			body := rec.Body.String()
			if strings.Contains(body, revealSecret) {
				t.Fatalf("F9 %s leaked secret: %s", tc.name, body)
			}
			if strings.Contains(body, marker) {
				t.Fatalf("F9 %s leaked final_text marker: %s", tc.name, body)
			}
		})
	}

	t.Run("owner_no_view", func(t *testing.T) {
		w.members.setRole("viewer", httpSpace, srv.RoleMember)
		t.Cleanup(func() { w.members.setRole("viewer", httpSpace, srv.RoleViewer) })
		rec := revealGET(t, w, "token-viewer", revealAPIPrefix+token)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("F9 owner_no_view status %d, want 403. body: %s", rec.Code, rec.Body.String())
		}
		assertNoRevealPlaintext(t, "F9 owner_no_view", rec)
		if strings.Contains(rec.Body.String(), marker) {
			t.Fatalf("F9 owner_no_view leaked final_text: %s", rec.Body.String())
		}
	})

	t.Run("expired_token", func(t *testing.T) {
		payload := decryptRevealToken(t, w, token)
		expired := resealRevealToken(t, w, payload, time.Now().Add(-time.Minute).Unix())
		rec := revealGET(t, w, "token-viewer", revealAPIPrefix+expired)
		if rec.Code != http.StatusForbidden && rec.Code != http.StatusGone {
			t.Fatalf("F9 expired status %d, want 403 or 410. body: %s", rec.Code, rec.Body.String())
		}
		assertNoRevealPlaintext(t, "F9 expired", rec)
		if strings.Contains(rec.Body.String(), marker) {
			t.Fatalf("F9 expired leaked final_text: %s", rec.Body.String())
		}
	})
}

// F10: request_sensitive_reveal MCP response has no secret and no restored body.
func TestRevealFinalText_F10_MCPResponseOmitsRestoredBody(t *testing.T) {
	w := newHTTPWorld(t)
	p := prepareRedactedKnowledge(t, w, "k-f10", "电话 $hidden["+revealSecret+"]")
	finalText := "答复如下：电话 $hidden[ref:" + p.refs[0] + "]，请保密"
	res, err, blob := callMCPToolRaw(t, p.session, revealToolName, map[string]any{
		"redaction_session_id": p.sessionID,
		"final_text":           finalText,
	})
	if err != nil || res == nil || res.IsError {
		t.Fatalf("F10 reveal call failed: %v %s", err, blob)
	}
	if strings.Contains(blob, revealSecret) {
		t.Fatalf("F10 MCP response contained the secret: %s", blob)
	}
	restored := "答复如下：电话 " + revealSecret + "，请保密"
	if strings.Contains(blob, restored) {
		t.Fatalf("F10 MCP response contained the restored body: %s", blob)
	}
	raw, _ := json.Marshal(res.StructuredContent)
	var payload map[string]any
	_ = json.Unmarshal(raw, &payload)
	if payload["status"] != "reveal_available" {
		t.Fatalf("F10 status = %#v, want reveal_available", payload["status"])
	}
	url, _ := payload["url"].(string)
	if strings.Contains(url, revealSecret) || strings.Contains(url, finalText) {
		t.Fatalf("F10 url carried secret or final_text: %q", url)
	}
}

// F11 is covered by the tightened S1/S2 equality assertions above.

// ---------------------------------------------------------------------------
// F12–F18: supplementary contracts from tester plan §5 gaps (2026-12-16).
// ---------------------------------------------------------------------------

func captureRevealLogs(t *testing.T) *strings.Builder {
	t.Helper()
	var buf strings.Builder
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &buf
}

func revealDataObject(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var envelope struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("reveal body is not the response envelope: %s", rec.Body.String())
	}
	if envelope.Data == nil {
		t.Fatalf("reveal body has no data object: %s", rec.Body.String())
	}
	return envelope.Data
}

func mustRevealStatus(t *testing.T, session *mcp.ClientSession, sessionID, finalText string, wantStatus string) map[string]any {
	t.Helper()
	args := map[string]any{"final_text": finalText}
	if sessionID != "" {
		args["redaction_session_id"] = sessionID
	}
	res, err, blob := callMCPToolRaw(t, session, revealToolName, args)
	if err != nil || res == nil || res.IsError || res.StructuredContent == nil {
		t.Fatalf("request_sensitive_reveal failed while expecting %s: %v %s", wantStatus, err, blob)
	}
	raw, _ := json.Marshal(res.StructuredContent)
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("structured content: %v", err)
	}
	if payload["status"] != wantStatus {
		t.Fatalf("status = %#v, want %s. body: %s", payload["status"], wantStatus, blob)
	}
	url, _ := payload["url"].(string)
	if strings.TrimSpace(url) != "" {
		t.Fatalf("%s must omit url, got %q", wantStatus, url)
	}
	return payload
}

// F12: newlines and runs of spaces in final_text survive restoration unchanged.
func TestRevealFinalText_F12_WhitespaceAndNewlinesPreserved(t *testing.T) {
	w := newHTTPWorld(t)
	p := prepareRedactedKnowledge(t, w, "k-f12", "电话 $hidden["+revealSecret+"]")
	finalText := "行首  \n\t电话 $hidden[ref:" + p.refs[0] + "]  \n行尾   "
	want := "行首  \n\t电话 " + revealSecret + "  \n行尾   "
	token := issueRevealURL(t, p, finalText)
	rec := revealGET(t, w, "token-viewer", revealAPIPrefix+token)
	assertRevealEquals(t, "F12", rec, want)
}

// F13: restored text is the bare secret, never the author shell $hidden[plaintext].
func TestRevealFinalText_F13_NoAuthorHiddenShell(t *testing.T) {
	w := newHTTPWorld(t)
	p := prepareRedactedKnowledge(t, w, "k-f13", "标记 $hidden["+revealSecret+"]")
	finalText := "结果：$hidden[ref:" + p.refs[0] + "]"
	want := "结果：" + revealSecret
	token := issueRevealURL(t, p, finalText)
	rec := revealGET(t, w, "token-viewer", revealAPIPrefix+token)
	assertRevealEquals(t, "F13", rec, want)
	got := revealContent(t, rec)
	if strings.Contains(got, "$hidden["+revealSecret+"]") {
		t.Fatalf("F13 restored the author $hidden[plaintext] shell: %q", got)
	}
	if strings.Contains(got, "$hidden[") {
		t.Fatalf("F13 still contains a $hidden[ marker: %q", got)
	}
}

// F14: after a hit saves final_text, no_hit / forbidden / session_expired /
// invalid_argument must not overwrite or clear it. The original reveal link
// still restores that first final_text.
//
// How each status is triggered on develop (real Decide paths, no fakes):
//   no_hit            — same session, final_text without this session's ref
//   forbidden         — another user (chief) presents this session id
//   session_expired   — Decide with a missing session id (does not delete ours)
//   invalid_argument  — empty final_text with this session id (rejected before load)
func TestRevealFinalText_F14_NonHitStatusesDoNotClobberSavedFinalText(t *testing.T) {
	w := newHTTPWorld(t)
	p := prepareRedactedKnowledge(t, w, "k-f14", "电话 $hidden["+revealSecret+"]")
	first := "第一次保存正文 UNIQUE_F14_BODY $hidden[ref:" + p.refs[0] + "]"
	want := "第一次保存正文 UNIQUE_F14_BODY " + revealSecret
	token := issueRevealURL(t, p, first)

	t.Run("no_hit", func(t *testing.T) {
		mustRevealStatus(t, p.session, p.sessionID, "这段没有本会话 ref，只是总结。", "no_hit")
		rec := revealGET(t, w, "token-viewer", revealAPIPrefix+token)
		assertRevealEquals(t, "F14/no_hit", rec, want)
	})

	t.Run("forbidden", func(t *testing.T) {
		other := mcpSession(t, w, "token-chief", httpSpace)
		mustRevealStatus(t, other, p.sessionID, "借用 $hidden[ref:"+p.refs[0]+"]", "forbidden")
		rec := revealGET(t, w, "token-viewer", revealAPIPrefix+token)
		assertRevealEquals(t, "F14/forbidden", rec, want)
	})

	t.Run("session_expired", func(t *testing.T) {
		// Unknown session id → session_expired without touching our Redis key.
		mustRevealStatus(t, p.session, "missing-redaction-session-f14", "无关 $hidden[ref:"+p.refs[0]+"]", "session_expired")
		rec := revealGET(t, w, "token-viewer", revealAPIPrefix+token)
		assertRevealEquals(t, "F14/session_expired", rec, want)
	})

	t.Run("invalid_argument", func(t *testing.T) {
		mustRevealStatus(t, p.session, p.sessionID, "", "invalid_argument")
		rec := revealGET(t, w, "token-viewer", revealAPIPrefix+token)
		assertRevealEquals(t, "F14/invalid_argument", rec, want)
	})
}

// F15: Decide and reveal-path slog output must not contain final_text or the
// restored body. A unique marker avoids colliding with ordinary log fields.
func TestRevealFinalText_F15_LogsOmitFinalTextAndRestoredBody(t *testing.T) {
	w := newHTTPWorld(t)
	p := prepareRedactedKnowledge(t, w, "k-f15", "电话 $hidden["+revealSecret+"]")
	const marker = "UNIQUE_FINAL_TEXT_MARKER_F15_7c3e9a2b"
	finalText := marker + " 电话 $hidden[ref:" + p.refs[0] + "]"
	restored := marker + " 电话 " + revealSecret

	logs := captureRevealLogs(t)
	token := issueRevealURL(t, p, finalText)
	rec := revealGET(t, w, "token-viewer", revealAPIPrefix+token)
	if rec.Code != http.StatusOK {
		t.Fatalf("F15 reveal status %d, want 200 so the reveal path ran. body: %s", rec.Code, rec.Body.String())
	}
	out := logs.String()
	if strings.Contains(out, marker) {
		t.Fatalf("F15 logs contained the final_text marker %q: %s", marker, out)
	}
	if strings.Contains(out, revealSecret) {
		t.Fatalf("F15 logs contained the secret: %s", out)
	}
	if strings.Contains(out, restored) {
		t.Fatalf("F15 logs contained the restored body: %s", out)
	}
	if strings.Contains(out, finalText) {
		t.Fatalf("F15 logs contained raw final_text: %s", out)
	}
}

// F16: when mapping TTL is already exhausted, a hit is session_expired: no URL
// and the mapping key is not rewritten.
func TestRevealFinalText_F16_ExhaustedMappingTTLDoesNotRewriteOrIssueURL(t *testing.T) {
	w := newHTTPWorld(t)
	p := prepareRedactedKnowledge(t, w, "k-f16", "电话 $hidden["+revealSecret+"]")
	key := revealSessionKeyPrefix + p.sessionID
	if !p.mr.Exists(key) {
		t.Fatalf("precondition: mapping key %s missing after Apply", key)
	}
	p.mr.FastForward(24*time.Hour + time.Hour)
	if p.mr.Exists(key) {
		t.Fatalf("precondition: mapping key %s still present after FastForward past TTL", key)
	}

	res, err, blob := callMCPToolRaw(t, p.session, revealToolName, map[string]any{
		"redaction_session_id": p.sessionID,
		"final_text":           "过期后仍引用 $hidden[ref:" + p.refs[0] + "]",
	})
	if err != nil || res == nil || res.IsError || res.StructuredContent == nil {
		t.Fatalf("F16 Decide call failed: %v %s", err, blob)
	}
	raw, _ := json.Marshal(res.StructuredContent)
	var payload map[string]any
	_ = json.Unmarshal(raw, &payload)
	if payload["status"] != "session_expired" {
		t.Fatalf("F16 status = %#v, want session_expired. body: %s", payload["status"], blob)
	}
	url, _ := payload["url"].(string)
	if strings.TrimSpace(url) != "" {
		t.Fatalf("F16 issued url %q after mapping TTL exhausted", url)
	}
	if strings.Contains(blob, revealSecret) {
		t.Fatalf("F16 response leaked secret: %s", blob)
	}
	if p.mr.Exists(key) {
		t.Fatalf("F16 rewrote mapping key %s after TTL exhaustion", key)
	}
}

// F17: both the first (old) link and the second (new) link show the latest
// restored final_text.
func TestRevealFinalText_F17_OldAndNewLinksShowLatestFinalText(t *testing.T) {
	w := newHTTPWorld(t)
	p := prepareRedactedKnowledge(t, w, "k-f17", "电话 $hidden["+revealSecret+"]")
	first := "第一次：电话 $hidden[ref:" + p.refs[0] + "]"
	token1 := issueRevealURL(t, p, first)
	second := "第二次更新：号码是 $hidden[ref:" + p.refs[0] + "] 结束"
	token2 := issueRevealURL(t, p, second)
	want := "第二次更新：号码是 " + revealSecret + " 结束"

	t.Run("old_link", func(t *testing.T) {
		rec := revealGET(t, w, "token-viewer", revealAPIPrefix+token1)
		assertRevealEquals(t, "F17/old_link", rec, want)
	})
	t.Run("new_link", func(t *testing.T) {
		rec := revealGET(t, w, "token-viewer", revealAPIPrefix+token2)
		assertRevealEquals(t, "F17/new_link", rec, want)
	})
}

// F18: a successful reveal JSON data object has only the content key — no
// session id and no refs map.
func TestRevealFinalText_F18_SuccessDataHasOnlyContentKey(t *testing.T) {
	w := newHTTPWorld(t)
	p := prepareRedactedKnowledge(t, w, "k-f18", "电话 $hidden["+revealSecret+"]")
	finalText := "答复 $hidden[ref:" + p.refs[0] + "]"
	want := "答复 " + revealSecret
	token := issueRevealURL(t, p, finalText)
	rec := revealGET(t, w, "token-viewer", revealAPIPrefix+token)
	if rec.Code != http.StatusOK {
		t.Fatalf("F18 status %d, want 200. body: %s", rec.Code, rec.Body.String())
	}
	data := revealDataObject(t, rec)
	if len(data) != 1 {
		t.Fatalf("F18 data keys = %#v, want only content", data)
	}
	content, ok := data["content"].(string)
	if !ok {
		t.Fatalf("F18 data.content missing or not a string: %#v", data["content"])
	}
	if content != want {
		t.Fatalf("F18 data.content = %q, want %q", content, want)
	}
	for _, forbidden := range []string{"session_id", "redaction_session_id", "refs", "final_text", "user_id", "space_id"} {
		if _, exists := data[forbidden]; exists {
			t.Fatalf("F18 data unexpectedly includes %q: %#v", forbidden, data)
		}
	}
	raw := rec.Body.String()
	if strings.Contains(raw, p.sessionID) {
		t.Fatalf("F18 success body exposed session id %s: %s", p.sessionID, raw)
	}
}
