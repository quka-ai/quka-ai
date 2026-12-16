package tools_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/gin-gonic/gin"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/pgvector/pgvector-go"

	"github.com/quka-ai/quka-ai/app/core"
	"github.com/quka-ai/quka-ai/app/core/srv"
	"github.com/quka-ai/quka-ai/app/store/sqlstore"
	"github.com/quka-ai/quka-ai/pkg/ai"
	mcppkg "github.com/quka-ai/quka-ai/pkg/mcp"
	"github.com/quka-ai/quka-ai/pkg/mcp/auth"
	pkgsql "github.com/quka-ai/quka-ai/pkg/sqlstore"
	"github.com/quka-ai/quka-ai/pkg/types"
	"github.com/quka-ai/quka-ai/pkg/utils"
)

// mcpContentByteLimit is the approved plaintext cap: Go len(content) on the
// UTF-8 string before encryption. 500_000 follows this repo's decimal KB
// (the agent tool calls 100000 "100KB"). 512000 and 500*1024 are wrong.
const mcpContentByteLimit = 500_000

const (
	mcpAppID      = "test-app"
	mcpEncryptKey = "0123456789abcdef0123456789abcdef"
	mcpSpace      = "space-1"
	mcpOtherSpace = "space-2"
)

func init() {
	gin.SetMode(gin.TestMode)
	sql.Register("quka-contract-tx", txDriver{})
	if len(mcpEncryptKey) != 32 {
		panic("mcpEncryptKey must be 32 bytes")
	}
}

type mcpWorld struct {
	t         *testing.T
	core      *core.Core
	knowledge *memKnowledge
	vectors   *memVectors
	users     *memUsers
	tokens    *memTokens
	members   *memMembership
	resources *memResources
	chunks    *memChunks
	memories  *memMemories
	baseURL   string
}

func newMCPWorld(t *testing.T, encrypt bool) *mcpWorld {
	t.Helper()
	key := ""
	if encrypt {
		key = mcpEncryptKey
	}
	knowledge := newMemKnowledge()
	vectors := newMemVectors()
	users := newMemUsers()
	tokens := newMemTokens()
	members := newMemMembership()
	resources := newMemResources()
	chunks := newMemChunks()
	memories := newMemMemories()
	c := &core.Core{}
	c.Plugins = &fixturePlugin{appid: mcpAppID, key: key}
	provider := &sqlstore.Provider{}
	installNoopTx(provider)
	setUnexported(provider, "stores", &sqlstore.Stores{
		KnowledgeStore:      knowledge,
		VectorStore:         vectors,
		UserStore:           users,
		AccessTokenStore:    tokens,
		UserSpaceStore:      members,
		ResourceStore:       resources,
		KnowledgeChunkStore: chunks,
		MemoryStore:         memories,
		MemoryBindingStore:  memBindings{},
		MemoryEdgeStore:     memEdges{},
	})
	setUnexported(c, "stores", func() *sqlstore.Provider { return provider })
	setUnexported(c, "srv", srv.SetupSrvs())

	w := &mcpWorld{
		t:         t,
		core:      c,
		knowledge: knowledge,
		vectors:   vectors,
		users:     users,
		tokens:    tokens,
		members:   members,
		resources: resources,
		chunks:    chunks,
		memories:  memories,
	}
	w.seedDirectory()

	router := gin.New()
	router.Use(gin.Recovery())
	router.Any("/api/v1/mcp", mcppkg.MCPStreamableHandler(c))
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	w.baseURL = server.URL
	return w
}

func (w *mcpWorld) seedDirectory() {
	type actor struct {
		id, token, role string
	}
	actors := []actor{
		{"chief", "token-chief", srv.RoleChief},
		{"admin", "token-admin", srv.RoleAdmin},
		{"editor", "token-editor", srv.RoleEditor},
		{"viewer", "token-viewer", srv.RoleViewer},
		{"member", "token-member", srv.RoleMember},
	}
	for _, a := range actors {
		w.addUser(a.id, a.token, mcpSpace, a.role)
		w.seedKnowledge(a.id, mcpSpace, "k-"+a.id, "body-of-"+a.id, types.DEFAULT_RESOURCE)
	}
	w.addUser("outsider", "token-outsider", "", "")
	// "notes" is a real quka_resource row so existing resource-rebind cases
	// stay valid once a non-default id must exist in the table.
	w.resources.put(types.Resource{
		ID:      "notes",
		SpaceID: mcpSpace,
		Title:   "notes",
		Tag:     "resources",
	})
	w.tokens.put(&types.AccessToken{
		Appid:     mcpAppID,
		UserID:    "chief",
		Token:     "token-expired",
		ExpiresAt: time.Now().Add(-time.Hour).Unix(),
	})
	w.join("chief", mcpOtherSpace, srv.RoleChief)
	w.join("editor", mcpOtherSpace, srv.RoleEditor)
	w.join("viewer", mcpOtherSpace, srv.RoleViewer)
	w.seedKnowledge("viewer", mcpSpace, "k-memory", "SECRET_MEMORY_BACKING_DO_NOT_LEAK", types.MEMORY_BACKING_RESOURCE)
}

func (w *mcpWorld) addUser(id, token, spaceID, role string) {
	w.users.put(&types.User{ID: id, Appid: mcpAppID, Name: id, PlanID: "pro"})
	w.tokens.put(&types.AccessToken{
		Appid:     mcpAppID,
		UserID:    id,
		Token:     token,
		ExpiresAt: time.Now().Add(24 * time.Hour).Unix(),
	})
	if spaceID != "" {
		w.join(id, spaceID, role)
	}
}

func (w *mcpWorld) join(userID, spaceID, role string) {
	w.members.put(&types.UserSpace{UserID: userID, SpaceID: spaceID, Role: role})
}

func (w *mcpWorld) seedKnowledge(userID, spaceID, id, plain, resource string) {
	w.t.Helper()
	enc, err := w.core.EncryptData([]byte(plain))
	if err != nil {
		w.t.Fatalf("seed encrypt: %v", err)
	}
	w.knowledge.put(types.Knowledge{
		ID:          id,
		SpaceID:     spaceID,
		UserID:      userID,
		Title:       "title-" + id,
		Resource:    resource,
		Content:     types.KnowledgeContent(enc),
		ContentType: types.KNOWLEDGE_CONTENT_TYPE_MARKDOWN,
		Stage:       types.KNOWLEDGE_STAGE_DONE,
	})
	if resource != types.MEMORY_BACKING_RESOURCE {
		w.vectors.seed(spaceID, id, userID)
		w.vectors.tagResource(spaceID, id, resource)
	}
}

func (w *mcpWorld) sessionHeaders(t *testing.T, token, spaceID string, extra http.Header) *mcp.ClientSession {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	header := make(http.Header)
	header.Set("Authorization", "Bearer "+token)
	header.Set("X-Space-ID", spaceID)
	for key, values := range extra {
		header.Del(key)
		for _, value := range values {
			header.Add(key, value)
		}
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "quka-contract", Version: "v0"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   w.baseURL + "/api/v1/mcp",
		HTTPClient: &http.Client{Transport: headerRoundTripper{header: header}},
		MaxRetries: -1,
	}, nil)
	if err != nil {
		t.Fatalf("header auth connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func (w *mcpWorld) plaintext(content types.KnowledgeContent) string {
	w.t.Helper()
	plain, err := w.core.DecryptData([]byte(content))
	if err != nil {
		w.t.Fatalf("decrypt stored content (%d bytes): %v", len(content), err)
	}
	return string(plain)
}

func (w *mcpWorld) session(t *testing.T, token, spaceID string) *mcp.ClientSession {
	t.Helper()
	session, err := w.dial(t, "Bearer "+token, spaceID, "")
	if err != nil {
		t.Fatalf("header auth connect: %v", err)
	}
	return session
}

func (w *mcpWorld) dial(t *testing.T, authorization, spaceID, queryToken string) (*mcp.ClientSession, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	header := make(http.Header)
	endpoint := w.baseURL + "/api/v1/mcp"
	if queryToken != "" {
		endpoint += "?token=" + queryToken + "&space_id=" + spaceID
	} else {
		header.Set("Authorization", authorization)
		header.Set("X-Space-ID", spaceID)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "quka-contract", Version: "v0"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   endpoint,
		HTTPClient: &http.Client{Transport: headerRoundTripper{header: header}},
		MaxRetries: -1,
	}, nil)
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { _ = session.Close() })
	return session, nil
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

func callTool(t *testing.T, session *mcp.ClientSession, name string, args any) (*mcp.CallToolResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
}

func isUnknownTool(err error, name string) bool {
	return err != nil && strings.Contains(err.Error(), "unknown tool") && strings.Contains(err.Error(), name)
}

func requireTool(t *testing.T, name string, err error) {
	t.Helper()
	if isUnknownTool(err, name) {
		t.Fatalf("%s is not registered: %v", name, err)
	}
}

func toolText(res *mcp.CallToolResult) string {
	if res == nil {
		return ""
	}
	var b strings.Builder
	for _, content := range res.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			b.WriteString(text.Text)
		}
	}
	return b.String()
}

func toolBlob(res *mcp.CallToolResult, err error) string {
	parts := []string{toolText(res)}
	if err != nil {
		parts = append(parts, err.Error())
	}
	if res != nil && res.StructuredContent != nil {
		raw, _ := json.Marshal(res.StructuredContent)
		parts = append(parts, string(raw))
	}
	return strings.Join(parts, "\n")
}

func structuredMap(t *testing.T, res *mcp.CallToolResult) map[string]any {
	t.Helper()
	if res == nil || res.StructuredContent == nil {
		t.Fatalf("missing structured content: %s", toolText(res))
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshal structured content: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("structured content is not an object: %s", raw)
	}
	return out
}

func stringField(t *testing.T, m map[string]any, key string) string {
	t.Helper()
	value, ok := m[key].(string)
	if !ok || value == "" {
		t.Fatalf("structured %s = %#v, want a non-empty string", key, m[key])
	}
	return value
}

func updatedFields(t *testing.T, m map[string]any) []string {
	t.Helper()
	raw, ok := m["updated_fields"].([]any)
	if !ok || len(raw) == 0 {
		t.Fatalf("updated_fields = %#v, want a non-empty list", m["updated_fields"])
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		text, ok := item.(string)
		if !ok || text == "" {
			t.Fatalf("updated_fields entry %#v is not a string", item)
		}
		out = append(out, text)
	}
	return out
}

func containsField(fields []string, want string) bool {
	for _, field := range fields {
		if field == want {
			return true
		}
	}
	return false
}

func permissionDenied(res *mcp.CallToolResult, err error) bool {
	msg := strings.ToLower(toolBlob(res, err))
	return strings.Contains(msg, "permission") || strings.Contains(msg, "denied") || strings.Contains(msg, "forbidden") || strings.Contains(msg, "not allowed")
}

func overLimitMessage(res *mcp.CallToolResult, err error) bool {
	msg := strings.ToLower(toolBlob(res, err))
	for _, hint := range []string{"500", "limit", "too long", "too large", "exceed", "size", "length", "invalidargument", "invalid argument", "超", "长度", "字节"} {
		if strings.Contains(msg, hint) {
			return true
		}
	}
	return false
}

func validateMCP(w *mcpWorld, rawURL string, header map[string]string) (*auth.UserContext, error) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	req := httptest.NewRequest(http.MethodPost, rawURL, nil)
	for key, value := range header {
		req.Header.Set(key, value)
	}
	c.Request = req
	return auth.ValidateRequest(c, w.core)
}

func userIDForToken(token string) string {
	return strings.TrimPrefix(token, "token-")
}

func createKnowledge(t *testing.T, w *mcpWorld, session *mcp.ClientSession, content string) string {
	t.Helper()
	before := w.knowledge.ids()
	res, err := callTool(t, session, "create_knowledge", map[string]any{"content": content})
	if err != nil || res == nil || res.IsError {
		t.Fatalf("create_knowledge failed: %v %s", err, toolText(res))
	}
	id := stringField(t, structuredMap(t, res), "id")
	created := w.knowledge.createdSince(before)
	if len(created) != 1 || created[0].ID != id {
		t.Fatalf("create reported id %s but stored %d new rows", id, len(created))
	}
	return id
}

func assertCreateRejected(t *testing.T, w *mcpWorld, session *mcp.ClientSession, body string) {
	t.Helper()
	before := w.knowledge.ids()
	res, err := callTool(t, session, "create_knowledge", map[string]any{"content": body})
	created := w.knowledge.createdSince(before)
	rejected := err != nil || (res != nil && res.IsError)
	if !rejected {
		if len(created) == 1 {
			stored := w.plaintext(created[0].Content)
			if stored != body {
				t.Fatalf("create stored %d bytes of a %d byte body; over-limit content must be rejected, not truncated or sliced", len(stored), len(body))
			}
		}
		t.Fatalf("create_knowledge accepted plaintext of %d bytes; len(content) > %d must be rejected (500_000, not 512000, not rune count, not ciphertext length)", len(body), mcpContentByteLimit)
	}
	if len(created) != 0 {
		t.Fatalf("over-limit create returned an error but stored %d rows", len(created))
	}
	if !overLimitMessage(res, err) {
		t.Fatalf("over-limit create was rejected but the error does not identify the %d byte plaintext limit: %s", mcpContentByteLimit, toolBlob(res, err))
	}
}

func assertUpdateContent(t *testing.T, w *mcpWorld, session *mcp.ClientSession, id, body string, reject bool) {
	t.Helper()
	before := w.plaintext(w.knowledge.mustGet(mcpSpace, id).Content)
	res, err := callTool(t, session, "update_knowledge", map[string]any{
		"id":      id,
		"content": body,
	})
	requireTool(t, "update_knowledge", err)
	plain := w.plaintext(w.knowledge.mustGet(mcpSpace, id).Content)
	if reject {
		if err == nil && res != nil && !res.IsError {
			if plain != body {
				t.Fatalf("update stored %d bytes of a %d byte body; over-limit content must be rejected, not truncated", len(plain), len(body))
			}
			t.Fatalf("update_knowledge accepted plaintext of %d bytes; len(content) > %d must be rejected with no truncation", len(body), mcpContentByteLimit)
		}
		if plain != before {
			t.Fatalf("rejected update changed the stored body")
		}
		if !overLimitMessage(res, err) {
			t.Fatalf("over-limit update was rejected but the error does not identify the %d byte plaintext limit: %s", mcpContentByteLimit, toolBlob(res, err))
		}
		return
	}
	if err != nil || res == nil || res.IsError {
		t.Fatalf("update of %d plaintext bytes was rejected (limit is %d before encryption, not 512000): %v %s", len(body), mcpContentByteLimit, err, toolText(res))
	}
	if plain != body {
		t.Fatalf("stored plaintext bytes %d, want %d", len(plain), len(body))
	}
}

func postMCP(t *testing.T, url, authorization, body, spaceID string) *httptest.ResponseRecorder {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	if spaceID != "" {
		req.Header.Set("X-Space-ID", spaceID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	payload, _ := io.ReadAll(resp.Body)
	rec := httptest.NewRecorder()
	rec.Code = resp.StatusCode
	_, _ = rec.Body.Write(payload)
	return rec
}

func setUnexported(target any, name string, value any) {
	rv := reflect.ValueOf(target)
	if rv.Kind() != reflect.Pointer || rv.IsNil() {
		panic("setUnexported target must be a non-nil pointer")
	}
	elem := rv.Elem()
	field, ok := elem.Type().FieldByName(name)
	if !ok {
		panic("missing field " + name)
	}
	reflect.NewAt(field.Type, unsafe.Add(unsafe.Pointer(elem.UnsafeAddr()), field.Offset)).Elem().Set(reflect.ValueOf(value))
}

type fixturePlugin struct {
	appid                 string
	key                   string
	copyKnowledgeIntoDocs bool
	rerankKeepsAll        bool
}

func (p *fixturePlugin) Name() string             { return "contract" }
func (p *fixturePlugin) Install(*core.Core) error { return nil }
func (p *fixturePlugin) DefaultAppid() string     { return p.appid }
func (p *fixturePlugin) TryLock(context.Context, string) (bool, error) {
	return true, nil
}
func (p *fixturePlugin) UseLimiter(*gin.Context, string, string, ...core.LimitOption) core.Limiter {
	return nil
}
func (p *fixturePlugin) FileStorage() core.FileStorage { return nil }
func (p *fixturePlugin) CreateUserDefaultPlan(context.Context, string, string) (string, error) {
	return "pro", nil
}
func (p *fixturePlugin) AIChatLogic(string) core.AIChatLogic { return nil }
func (p *fixturePlugin) GetChatSessionSeqID(context.Context, string, string) (int64, error) {
	return 1, nil
}
func (p *fixturePlugin) GenMessageID() string { return "msg-contract" }
func (p *fixturePlugin) EncryptData(data []byte) ([]byte, error) {
	if p.key == "" {
		return append([]byte(nil), data...), nil
	}
	return utils.EncryptCFB(data, []byte(p.key))
}
func (p *fixturePlugin) DecryptData(data []byte) ([]byte, error) {
	if p.key == "" {
		return append([]byte(nil), data...), nil
	}
	if len(data) == 0 {
		return []byte{}, nil
	}
	return utils.DecryptCFB(data, []byte(p.key))
}
func (p *fixturePlugin) DeleteSpace(context.Context, string) error { return nil }
func (p *fixturePlugin) Rerank(_ string, knowledges []*types.Knowledge) ([]*types.Knowledge, *ai.Usage, error) {
	if p.rerankKeepsAll {
		return knowledges, nil, nil
	}
	return nil, nil, nil
}
func (p *fixturePlugin) AppendKnowledgeContentToDocs(docs []*types.PassageInfo, knowledges []*types.Knowledge) ([]*types.PassageInfo, error) {
	if !p.copyKnowledgeIntoDocs {
		return docs, nil
	}
	for _, knowledge := range knowledges {
		if knowledge == nil {
			continue
		}
		docs = append(docs, &types.PassageInfo{
			ID:       knowledge.ID,
			Title:    knowledge.Title,
			Content:  knowledge.Content.String(),
			Resource: knowledge.Resource,
			DateTime: knowledge.MaybeDate,
		})
	}
	return docs, nil
}

func pairKey(a, b string) string { return a + "\x00" + b }

type memKnowledge struct {
	mu              sync.Mutex
	rows            map[string]*types.Knowledge
	lastUpdate      types.UpdateKnowledgeArgs
	expiredAtWrites int
}

func newMemKnowledge() *memKnowledge {
	return &memKnowledge{rows: map[string]*types.Knowledge{}}
}

func (s *memKnowledge) put(k types.Knowledge) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := cloneKnowledge(k)
	s.rows[pairKey(k.SpaceID, k.ID)] = &cp
}

func (s *memKnowledge) mustGet(spaceID, id string) *types.Knowledge {
	row, err := s.GetKnowledge(context.Background(), spaceID, id)
	if err != nil {
		panic(err)
	}
	return row
}

func (s *memKnowledge) ids() map[string]struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]struct{}, len(s.rows))
	for key := range s.rows {
		out[key] = struct{}{}
	}
	return out
}

func (s *memKnowledge) createdSince(before map[string]struct{}) []*types.Knowledge {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*types.Knowledge
	for key, row := range s.rows {
		if _, ok := before[key]; ok {
			continue
		}
		cp := cloneKnowledge(*row)
		out = append(out, &cp)
	}
	return out
}

func cloneKnowledge(k types.Knowledge) types.Knowledge {
	k.Content = append(types.KnowledgeContent(nil), k.Content...)
	k.Tags = append(pq.StringArray(nil), k.Tags...)
	return k
}

func (s *memKnowledge) GetTable(...interface{}) string { return "knowledge" }
func (s *memKnowledge) Create(_ context.Context, data types.Knowledge) error {
	s.put(data)
	return nil
}
func (s *memKnowledge) BatchCreate(context.Context, []*types.Knowledge) error {
	panic("test double: KnowledgeStore.BatchCreate")
}
func (s *memKnowledge) GetKnowledge(_ context.Context, spaceID, id string) (*types.Knowledge, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.rows[pairKey(spaceID, id)]
	if row == nil {
		return nil, sql.ErrNoRows
	}
	cp := cloneKnowledge(*row)
	return &cp, nil
}
func (s *memKnowledge) GetByRelDocID(context.Context, string, string) (*types.Knowledge, error) {
	panic("test double: KnowledgeStore.GetByRelDocID")
}
func (s *memKnowledge) BatchGetByRelDocIDs(context.Context, string, []string) (map[string]*types.Knowledge, error) {
	panic("test double: KnowledgeStore.BatchGetByRelDocIDs")
}
func (s *memKnowledge) Update(_ context.Context, spaceID, id string, data types.UpdateKnowledgeArgs) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastUpdate = data
	row := s.rows[pairKey(spaceID, id)]
	if row == nil {
		return sql.ErrNoRows
	}
	if data.Title != "" {
		row.Title = data.Title
	}
	if len(data.Content) > 0 {
		row.Content = append(types.KnowledgeContent(nil), data.Content...)
	}
	if data.ContentType != "" {
		row.ContentType = data.ContentType
	}
	if data.Stage != 0 {
		row.Stage = data.Stage
	}
	if data.Kind != "" {
		row.Kind = data.Kind
	}
	if len(data.Tags) != 0 {
		row.Tags = append(pq.StringArray(nil), data.Tags...)
	}
	if data.Resource != "" {
		row.Resource = data.Resource
	}
	if data.Summary != "" {
		row.Summary = data.Summary
	}
	row.RetryTimes = 0
	return nil
}
func (s *memKnowledge) Delete(context.Context, string, string) error {
	panic("test double: KnowledgeStore.Delete")
}
func (s *memKnowledge) DeleteAll(context.Context, string) error {
	panic("test double: KnowledgeStore.DeleteAll")
}
func (s *memKnowledge) BatchDelete(_ context.Context, ids []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	drop := map[string]struct{}{}
	for _, id := range ids {
		drop[id] = struct{}{}
	}
	for key, row := range s.rows {
		if _, ok := drop[row.ID]; ok {
			delete(s.rows, key)
		}
	}
	return nil
}
func (s *memKnowledge) ListKnowledges(_ context.Context, opts types.GetKnowledgeOptions, _, _ uint64) ([]*types.Knowledge, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*types.Knowledge
	for _, row := range s.rows {
		if knowledgeMatches(row, opts) {
			cp := cloneKnowledge(*row)
			out = append(out, &cp)
		}
	}
	return out, nil
}
func (s *memKnowledge) ListKnowledgeIDs(ctx context.Context, opts types.GetKnowledgeOptions, page, pageSize uint64) ([]string, error) {
	list, err := s.ListKnowledges(ctx, opts, page, pageSize)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(list))
	for _, row := range list {
		ids = append(ids, row.ID)
	}
	return ids, nil
}
func (s *memKnowledge) Total(ctx context.Context, opts types.GetKnowledgeOptions) (uint64, error) {
	list, err := s.ListKnowledges(ctx, opts, 0, 0)
	return uint64(len(list)), err
}
func (s *memKnowledge) ListLiteKnowledges(context.Context, types.GetKnowledgeOptions, uint64, uint64) ([]*types.KnowledgeLite, error) {
	panic("test double: KnowledgeStore.ListLiteKnowledges")
}
func (s *memKnowledge) FinishedStageSummarize(context.Context, string, string, ai.ChunkResult) error {
	panic("test double: KnowledgeStore.FinishedStageSummarize")
}
func (s *memKnowledge) FinishedStageEmbedding(context.Context, string, string) error {
	panic("test double: KnowledgeStore.FinishedStageEmbedding")
}
func (s *memKnowledge) SetRetryTimes(context.Context, string, string, int) error {
	panic("test double: KnowledgeStore.SetRetryTimes")
}
func (s *memKnowledge) ListProcessingKnowledges(context.Context, int, uint64, uint64) ([]types.Knowledge, error) {
	panic("test double: KnowledgeStore.ListProcessingKnowledges")
}
func (s *memKnowledge) ListFailedKnowledges(context.Context, types.KnowledgeStage, int, uint64, uint64) ([]types.Knowledge, error) {
	panic("test double: KnowledgeStore.ListFailedKnowledges")
}
func (s *memKnowledge) UpdateExpiredAt(_ context.Context, knowledgeID string, expiredAt int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expiredAtWrites++
	for _, row := range s.rows {
		if row.ID == knowledgeID {
			row.ExpiredAt = expiredAt
		}
	}
	return nil
}

func (s *memKnowledge) ExpiredAtWrites() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.expiredAtWrites
}

func knowledgeMatches(row *types.Knowledge, opts types.GetKnowledgeOptions) bool {
	if opts.SpaceID != "" && row.SpaceID != opts.SpaceID {
		return false
	}
	if opts.ID != "" && row.ID != opts.ID {
		return false
	}
	if len(opts.IDs) > 0 {
		found := false
		for _, id := range opts.IDs {
			if row.ID == id {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	if opts.UserID != "" && row.UserID != opts.UserID {
		return false
	}
	if opts.Resource != nil {
		if len(opts.Resource.Include) > 0 {
			found := false
			for _, id := range opts.Resource.Include {
				if row.Resource == id {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		} else {
			for _, id := range opts.Resource.Exclude {
				if row.Resource == id {
					return false
				}
			}
		}
	}
	if opts.Keywords != "" && row.ID != opts.Keywords && !strings.Contains(row.Title, opts.Keywords) {
		return false
	}
	if !opts.IncludeExpired && !opts.ExpiredOnly {
		if row.ExpiredAt != 0 && row.ExpiredAt <= time.Now().Unix() {
			return false
		}
	}
	return true
}

type memVectors struct {
	mu         sync.Mutex
	rows       map[string]string
	resourceOf map[string]string
	writes     int
	scripted   []types.QueryResult
}

func newMemVectors() *memVectors {
	return &memVectors{rows: map[string]string{}, resourceOf: map[string]string{}}
}

func (s *memVectors) seed(spaceID, knowledgeID, userID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows[pairKey(spaceID, knowledgeID)] = userID + ":1,2,3"
}

func (s *memVectors) tagResource(spaceID, knowledgeID, resource string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resourceOf[pairKey(spaceID, knowledgeID)] = resource
}

func (s *memVectors) Writes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writes
}

func (s *memVectors) mark(spaceID, knowledgeID string) {
	s.writes++
	s.rows[pairKey(spaceID, knowledgeID)] = "mutated"
}

func (s *memVectors) GetTable(...interface{}) string { return "vector" }
func (s *memVectors) Create(_ context.Context, data types.Vector) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mark(data.SpaceID, data.KnowledgeID)
	return nil
}
func (s *memVectors) BatchCreate(_ context.Context, datas []types.Vector) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, data := range datas {
		s.mark(data.SpaceID, data.KnowledgeID)
	}
	return nil
}
func (s *memVectors) GetVector(_ context.Context, spaceID, knowledgeID string) (*types.Vector, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.rows[pairKey(spaceID, knowledgeID)]; !ok {
		return nil, sql.ErrNoRows
	}
	return &types.Vector{ID: knowledgeID + "-vec", SpaceID: spaceID, KnowledgeID: knowledgeID, Embedding: pgvector.NewVector([]float32{1, 2, 3})}, nil
}
func (s *memVectors) Update(_ context.Context, spaceID, knowledgeID, _ string, _ pgvector.Vector) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mark(spaceID, knowledgeID)
	return nil
}
func (s *memVectors) Delete(_ context.Context, spaceID, knowledgeID, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writes++
	delete(s.rows, pairKey(spaceID, knowledgeID))
	return nil
}
func (s *memVectors) BatchDelete(_ context.Context, spaceID string, knowledgeIDs []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writes++
	for _, id := range knowledgeIDs {
		delete(s.rows, pairKey(spaceID, id))
	}
	return nil
}
func (s *memVectors) DeleteAll(context.Context, string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writes++
	s.rows = map[string]string{}
	return nil
}
func (s *memVectors) DeleteByResource(_ context.Context, spaceID, resource string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writes++
	for key, got := range s.resourceOf {
		if got != resource || !strings.HasPrefix(key, spaceID+"\x00") {
			continue
		}
		delete(s.rows, key)
		delete(s.resourceOf, key)
	}
	return nil
}
func (s *memVectors) ListVectors(context.Context, types.GetVectorsOptions, uint64, uint64) ([]types.Vector, error) {
	return nil, nil
}
func (s *memVectors) scriptQuery(hits []types.QueryResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.scripted = append([]types.QueryResult(nil), hits...)
}

func (s *memVectors) Query(context.Context, types.GetVectorsOptions, pgvector.Vector, uint64) ([]types.QueryResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.scripted != nil {
		return append([]types.QueryResult(nil), s.scripted...), nil
	}
	return nil, nil
}

type memUsers struct {
	mu   sync.Mutex
	byID map[string]*types.User
}

func newMemUsers() *memUsers { return &memUsers{byID: map[string]*types.User{}} }
func (s *memUsers) put(user *types.User) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *user
	s.byID[pairKey(user.Appid, user.ID)] = &cp
}
func (s *memUsers) GetTable(...interface{}) string { return "user" }
func (s *memUsers) Create(_ context.Context, data types.User) error {
	s.put(&data)
	return nil
}
func (s *memUsers) GetUser(_ context.Context, appid, id string) (*types.User, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	user := s.byID[pairKey(appid, id)]
	if user == nil {
		return nil, sql.ErrNoRows
	}
	cp := *user
	return &cp, nil
}
func (s *memUsers) GetByEmail(context.Context, string, string) (*types.User, error) {
	return nil, sql.ErrNoRows
}
func (s *memUsers) UpdateUserProfile(context.Context, string, string, string, string, string) error {
	panic("test double: UserStore.UpdateUserProfile")
}
func (s *memUsers) UpdateUserPassword(context.Context, string, string, string, string) error {
	panic("test double: UserStore.UpdateUserPassword")
}
func (s *memUsers) Delete(context.Context, string, string) error {
	panic("test double: UserStore.Delete")
}
func (s *memUsers) ListUsers(context.Context, types.ListUserOptions, uint64, uint64) ([]types.User, error) {
	panic("test double: UserStore.ListUsers")
}
func (s *memUsers) Total(context.Context, types.ListUserOptions) (int64, error) {
	panic("test double: UserStore.Total")
}
func (s *memUsers) ListUsersWithGlobalRole(context.Context, types.ListUserOptions, string, uint64, uint64) ([]types.UserWithRole, error) {
	panic("test double: UserStore.ListUsersWithGlobalRole")
}
func (s *memUsers) TotalWithGlobalRole(context.Context, types.ListUserOptions, string) (int64, error) {
	panic("test double: UserStore.TotalWithGlobalRole")
}
func (s *memUsers) UpdateUserPlan(context.Context, string, string, string) error {
	panic("test double: UserStore.UpdateUserPlan")
}
func (s *memUsers) BatchUpdateUserPlan(context.Context, string, []string, string) error {
	panic("test double: UserStore.BatchUpdateUserPlan")
}

type memTokens struct {
	mu      sync.Mutex
	byToken map[string]*types.AccessToken
}

func newMemTokens() *memTokens { return &memTokens{byToken: map[string]*types.AccessToken{}} }
func (s *memTokens) put(token *types.AccessToken) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *token
	s.byToken[pairKey(token.Appid, token.Token)] = &cp
}
func (s *memTokens) GetTable(...interface{}) string { return "access_token" }
func (s *memTokens) Create(_ context.Context, data types.AccessToken) error {
	s.put(&data)
	return nil
}
func (s *memTokens) GetAccessToken(_ context.Context, appid, token string) (*types.AccessToken, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.byToken[pairKey(appid, token)]
	if row == nil {
		return nil, sql.ErrNoRows
	}
	cp := *row
	return &cp, nil
}
func (s *memTokens) Delete(context.Context, string, string, int64) error {
	panic("test double: AccessTokenStore.Delete")
}
func (s *memTokens) Deletes(context.Context, string, string, []int64) error {
	panic("test double: AccessTokenStore.Deletes")
}
func (s *memTokens) ListAccessTokens(context.Context, string, string, uint64, uint64) ([]types.AccessToken, error) {
	panic("test double: AccessTokenStore.ListAccessTokens")
}
func (s *memTokens) ClearUserTokens(context.Context, string, string) error {
	panic("test double: AccessTokenStore.ClearUserTokens")
}
func (s *memTokens) Total(context.Context, string, string) (int64, error) {
	panic("test double: AccessTokenStore.Total")
}

type memMembership struct {
	mu   sync.Mutex
	rows map[string]*types.UserSpace
}

func newMemMembership() *memMembership {
	return &memMembership{rows: map[string]*types.UserSpace{}}
}
func (s *memMembership) put(row *types.UserSpace) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *row
	s.rows[pairKey(row.UserID, row.SpaceID)] = &cp
}
func (s *memMembership) GetTable(...interface{}) string { return "user_space" }
func (s *memMembership) Create(_ context.Context, data types.UserSpace) error {
	s.put(&data)
	return nil
}
func (s *memMembership) GetUserSpaceRole(_ context.Context, userID, spaceID string) (*types.UserSpace, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.rows[pairKey(userID, spaceID)]
	if row == nil {
		return nil, sql.ErrNoRows
	}
	cp := *row
	return &cp, nil
}
func (s *memMembership) GetSpaceChief(_ context.Context, spaceID string) (*types.UserSpace, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, row := range s.rows {
		if row.SpaceID == spaceID && row.Role == srv.RoleChief {
			cp := *row
			return &cp, nil
		}
	}
	return nil, sql.ErrNoRows
}
func (s *memMembership) Update(context.Context, string, string, string) error {
	panic("test double: UserSpaceStore.Update")
}
func (s *memMembership) List(_ context.Context, opts types.ListUserSpaceOptions, _, _ uint64) ([]types.UserSpace, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []types.UserSpace
	for _, row := range s.rows {
		if opts.UserID != "" && row.UserID != opts.UserID {
			continue
		}
		if opts.SpaceID != "" && row.SpaceID != opts.SpaceID {
			continue
		}
		out = append(out, *row)
	}
	return out, nil
}
func (s *memMembership) Total(ctx context.Context, opts types.ListUserSpaceOptions) (int64, error) {
	list, err := s.List(ctx, opts, 0, 0)
	return int64(len(list)), err
}
func (s *memMembership) Delete(context.Context, string, string) error {
	panic("test double: UserSpaceStore.Delete")
}
func (s *memMembership) DeleteAll(context.Context, string) error {
	panic("test double: UserSpaceStore.DeleteAll")
}
func (s *memMembership) ListSpaceUsers(_ context.Context, spaceID string) ([]string, error) {
	list, err := s.List(context.Background(), types.ListUserSpaceOptions{SpaceID: spaceID}, 0, 0)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(list))
	for _, row := range list {
		ids = append(ids, row.UserID)
	}
	return ids, nil
}

type memResources struct {
	mu   sync.Mutex
	rows map[string]*types.Resource
}

func newMemResources() *memResources {
	return &memResources{rows: map[string]*types.Resource{}}
}

func (s *memResources) put(row types.Resource) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := row
	s.rows[pairKey(row.SpaceID, row.ID)] = &cp
}

func (s *memResources) get(spaceID, id string) (types.Resource, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.rows[pairKey(spaceID, id)]
	if row == nil {
		return types.Resource{}, false
	}
	return *row, true
}

func (s *memResources) ids(spaceID string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, row := range s.rows {
		if spaceID == "" || row.SpaceID == spaceID {
			out = append(out, row.ID)
		}
	}
	return out
}

func (s *memResources) GetTable(...interface{}) string { return "resource" }
func (s *memResources) Create(_ context.Context, data types.Resource) error {
	s.put(data)
	return nil
}
func (s *memResources) GetResource(_ context.Context, spaceID, id string) (*types.Resource, error) {
	if id == "" || id == types.MEMORY_BACKING_RESOURCE || id == types.DEFAULT_RESOURCE {
		return nil, sql.ErrNoRows
	}
	row, ok := s.get(spaceID, id)
	if !ok {
		return nil, sql.ErrNoRows
	}
	return &row, nil
}
func (s *memResources) Update(_ context.Context, spaceID, id, title, desc, tag string, cycle int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.rows[pairKey(spaceID, id)]
	if row == nil {
		return sql.ErrNoRows
	}
	if title != "" {
		row.Title = title
	}
	row.Description = desc
	if tag != "" {
		row.Tag = tag
	}
	row.Cycle = cycle
	return nil
}
func (s *memResources) Delete(_ context.Context, spaceID, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.rows, pairKey(spaceID, id))
	return nil
}
func (s *memResources) DeleteAll(_ context.Context, spaceID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, row := range s.rows {
		if row.SpaceID == spaceID {
			delete(s.rows, key)
		}
	}
	return nil
}
func (s *memResources) ListResources(_ context.Context, spaceID string, _, _ uint64) ([]types.Resource, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []types.Resource
	for _, row := range s.rows {
		if row.SpaceID == spaceID {
			out = append(out, *row)
		}
	}
	return out, nil
}
func (s *memResources) ListUserResources(_ context.Context, userID string, _, _ uint64) ([]types.Resource, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []types.Resource
	for _, row := range s.rows {
		if row.UserID == userID {
			out = append(out, *row)
		}
	}
	return out, nil
}

type memChunks struct {
	mu   sync.Mutex
	rows map[string]*types.KnowledgeChunk
}

func newMemChunks() *memChunks { return &memChunks{rows: map[string]*types.KnowledgeChunk{}} }

func (s *memChunks) put(row types.KnowledgeChunk) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := row
	s.rows[pairKey(row.SpaceID, row.ID)] = &cp
}

func (s *memChunks) hasKnowledge(knowledgeID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, row := range s.rows {
		if row.KnowledgeID == knowledgeID {
			return true
		}
	}
	return false
}

func (s *memChunks) GetTable(...interface{}) string { return "knowledge_chunk" }
func (s *memChunks) Create(_ context.Context, data types.KnowledgeChunk) error {
	s.put(data)
	return nil
}
func (s *memChunks) BatchCreate(_ context.Context, data []*types.KnowledgeChunk) error {
	for _, row := range data {
		if row != nil {
			s.put(*row)
		}
	}
	return nil
}
func (s *memChunks) Get(_ context.Context, spaceID, _, id string) (*types.KnowledgeChunk, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.rows[pairKey(spaceID, id)]
	if row == nil {
		return nil, sql.ErrNoRows
	}
	cp := *row
	return &cp, nil
}
func (s *memChunks) Update(context.Context, string, string, string, string) error {
	return nil
}
func (s *memChunks) Delete(_ context.Context, spaceID, _, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.rows, pairKey(spaceID, id))
	return nil
}
func (s *memChunks) DeleteAll(_ context.Context, spaceID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, row := range s.rows {
		if row.SpaceID == spaceID {
			delete(s.rows, key)
		}
	}
	return nil
}
func (s *memChunks) BatchDelete(_ context.Context, spaceID, knowledgeID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, row := range s.rows {
		if row.SpaceID == spaceID && row.KnowledgeID == knowledgeID {
			delete(s.rows, key)
		}
	}
	return nil
}
func (s *memChunks) BatchDeleteByIDs(_ context.Context, knowledgeIDs []string) error {
	drop := map[string]struct{}{}
	for _, id := range knowledgeIDs {
		drop[id] = struct{}{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, row := range s.rows {
		if _, ok := drop[row.KnowledgeID]; ok {
			delete(s.rows, key)
		}
	}
	return nil
}
func (s *memChunks) List(_ context.Context, spaceID, knowledgeID string) ([]types.KnowledgeChunk, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []types.KnowledgeChunk
	for _, row := range s.rows {
		if row.SpaceID == spaceID && row.KnowledgeID == knowledgeID {
			out = append(out, *row)
		}
	}
	return out, nil
}

type memMemories struct {
	mu   sync.Mutex
	rows map[string]*types.Memory
}

func newMemMemories() *memMemories { return &memMemories{rows: map[string]*types.Memory{}} }

func (s *memMemories) put(row types.Memory) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := row
	s.rows[pairKey(row.SpaceID, row.ID)] = &cp
}

func (s *memMemories) has(spaceID, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rows[pairKey(spaceID, id)] != nil
}

func (s *memMemories) GetTable(...interface{}) string { return "memory" }
func (s *memMemories) Create(_ context.Context, data types.Memory) error {
	s.put(data)
	return nil
}
func (s *memMemories) Get(_ context.Context, spaceID, id string) (*types.Memory, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.rows[pairKey(spaceID, id)]
	if row == nil {
		return nil, sql.ErrNoRows
	}
	cp := *row
	return &cp, nil
}
func (s *memMemories) GetByKnowledgeID(_ context.Context, spaceID, knowledgeID string) (*types.Memory, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, row := range s.rows {
		if row.SpaceID == spaceID && row.KnowledgeID == knowledgeID {
			cp := *row
			return &cp, nil
		}
	}
	return nil, sql.ErrNoRows
}
func (s *memMemories) Update(context.Context, string, string, types.UpdateMemoryArgs) error {
	return nil
}
func (s *memMemories) Delete(_ context.Context, spaceID, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.rows, pairKey(spaceID, id))
	return nil
}
func (s *memMemories) DeleteByIDs(_ context.Context, spaceID string, ids []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		delete(s.rows, pairKey(spaceID, id))
	}
	return nil
}
func (s *memMemories) DeleteAll(_ context.Context, spaceID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, row := range s.rows {
		if row.SpaceID == spaceID {
			delete(s.rows, key)
		}
	}
	return nil
}
func (s *memMemories) List(_ context.Context, opts types.GetMemoryOptions, _, _ uint64) ([]types.Memory, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	want := map[string]struct{}{}
	for _, id := range opts.KnowledgeIDs {
		want[id] = struct{}{}
	}
	var out []types.Memory
	for _, row := range s.rows {
		if opts.SpaceID != "" && row.SpaceID != opts.SpaceID {
			continue
		}
		if len(want) > 0 {
			if _, ok := want[row.KnowledgeID]; !ok {
				continue
			}
		}
		out = append(out, *row)
	}
	return out, nil
}
func (s *memMemories) Total(ctx context.Context, opts types.GetMemoryOptions) (uint64, error) {
	list, err := s.List(ctx, opts, 0, 0)
	return uint64(len(list)), err
}

type memBindings struct{}

func (memBindings) GetTable(...interface{}) string                    { return "memory_binding" }
func (memBindings) Create(context.Context, types.MemoryBinding) error { return nil }
func (memBindings) Update(context.Context, string, string, types.MemoryBinding) error {
	return nil
}
func (memBindings) Delete(context.Context, string, string) error { return nil }
func (memBindings) DeleteByMemoryIDs(context.Context, string, []string) error {
	return nil
}
func (memBindings) DeleteAll(context.Context, string) error { return nil }
func (memBindings) List(context.Context, types.GetMemoryBindingOptions, uint64, uint64) ([]types.MemoryBinding, error) {
	return nil, nil
}

type memEdges struct{}

func (memEdges) GetTable(...interface{}) string                 { return "memory_edge" }
func (memEdges) Create(context.Context, types.MemoryEdge) error { return nil }
func (memEdges) Delete(context.Context, string, string) error   { return nil }
func (memEdges) DeleteByMemoryIDs(context.Context, string, []string) error {
	return nil
}
func (memEdges) DeleteAll(context.Context, string) error { return nil }
func (memEdges) List(context.Context, types.GetMemoryEdgeOptions, uint64, uint64) ([]types.MemoryEdge, error) {
	return nil, nil
}

func installNoopTx(provider *sqlstore.Provider) {
	db, err := sql.Open("quka-contract-tx", "")
	if err != nil {
		panic(err)
	}
	sp := &pkgsql.SqlProvider{}
	setUnexported(sp, "master", sqlx.NewDb(db, "quka-contract-tx"))
	setUnexported(provider, "SqlProvider", sp)
}

type txDriver struct{}

func (txDriver) Open(string) (driver.Conn, error) { return txConn{}, nil }

type txConn struct{}

func (txConn) Prepare(string) (driver.Stmt, error) { return txStmt{}, nil }
func (txConn) Close() error                        { return nil }
func (txConn) Begin() (driver.Tx, error)           { return txTx{}, nil }
func (txConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return txTx{}, nil
}

type txTx struct{}

func (txTx) Commit() error   { return nil }
func (txTx) Rollback() error { return nil }

type txStmt struct{}

func (txStmt) Close() error  { return nil }
func (txStmt) NumInput() int { return -1 }
func (txStmt) Exec([]driver.Value) (driver.Result, error) {
	return driver.RowsAffected(0), nil
}
func (txStmt) Query([]driver.Value) (driver.Rows, error) {
	return nil, sql.ErrNoRows
}
