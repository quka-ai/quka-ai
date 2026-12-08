package service

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/gin-gonic/gin"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
	"github.com/pgvector/pgvector-go"

	"github.com/quka-ai/quka-ai/app/core"
	"github.com/quka-ai/quka-ai/app/core/srv"
	"github.com/quka-ai/quka-ai/app/store/sqlstore"
	"github.com/quka-ai/quka-ai/cmd/service/handler"
	"github.com/quka-ai/quka-ai/pkg/ai"
	pkgsql "github.com/quka-ai/quka-ai/pkg/sqlstore"
	"github.com/quka-ai/quka-ai/pkg/types"
	"github.com/quka-ai/quka-ai/pkg/utils"
)

func init() {
	gin.SetMode(gin.TestMode)
	sql.Register("quka-http-tx", httpTxDriver{})
}

// HTTP resource routes currently sit entirely under PermissionView, and Delete
// cascade-deletes knowledge. These tests lock the approved behavior: GET stays
// View, POST/PUT/DELETE require Edit, and delete is D2. They must fail until
// that behavior exists. HTTP Get of a missing id, including "knowledge", stays
// 200 with data null; it must not start returning a synthesized object.

func TestHTTPResource_ReadStaysView(t *testing.T) {
	w := newHTTPWorld(t)
	w.resources.put(types.Resource{ID: "proj", SpaceID: httpSpace, Title: "Proj", Tag: "resources", Description: "d", Cycle: 1})

	rec := w.do(t, "token-viewer", http.MethodGet, "/"+httpSpace+"/resource/list", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("viewer list status %d body %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"id":"knowledge"`) && !strings.Contains(rec.Body.String(), `"id": "knowledge"`) {
		t.Fatalf("viewer list did not include the virtual default category: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"id":"proj"`) && !strings.Contains(rec.Body.String(), `"id": "proj"`) {
		t.Fatalf("viewer list did not include the stored resource: %s", rec.Body.String())
	}

	rec = w.do(t, "token-viewer", http.MethodGet, "/"+httpSpace+"/resource?ID=proj", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "proj") {
		t.Fatalf("viewer get status %d body %s", rec.Code, rec.Body.String())
	}

	rec = w.do(t, "token-viewer", http.MethodGet, "/"+httpSpace+"/resource?ID=knowledge", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET knowledge status %d, want 200; HTTP Get stays a null payload when no row exists, not a synthesized object: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "resourceKnowledge") {
		t.Fatalf("HTTP Get synthesized the virtual default category: %s", rec.Body.String())
	}
	var payload struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode get: %v", err)
	}
	if len(payload.Data) != 0 && string(payload.Data) != "null" {
		t.Fatalf("GET knowledge data = %s, want null", payload.Data)
	}
}

func TestHTTPResource_WriteRequiresEdit(t *testing.T) {
	for _, role := range []struct{ token, id string }{
		{"token-chief", "by-chief"},
		{"token-admin", "by-admin"},
		{"token-editor", "by-editor"},
	} {
		role := role
		t.Run(role.token, func(t *testing.T) {
			w := newHTTPWorld(t)
			rec := w.do(t, role.token, http.MethodPost, "/"+httpSpace+"/resource", map[string]any{
				"id": role.id, "title": role.id, "tag": "resources",
			})
			if rec.Code != http.StatusOK {
				t.Fatalf("%s create status %d, chief/admin/editor must still write resources: %s", role.token, rec.Code, rec.Body.String())
			}
			if _, ok := w.resources.get(httpSpace, role.id); !ok {
				t.Fatal("create returned 200 but stored no row")
			}
		})
	}

	t.Run("viewer", func(t *testing.T) {
		w := newHTTPWorld(t)
		w.resources.put(types.Resource{ID: "proj", SpaceID: httpSpace, Title: "Proj", Tag: "resources"})
		rec := w.do(t, "token-viewer", http.MethodPost, "/"+httpSpace+"/resource", map[string]any{
			"id": "viewer-proj", "title": "Nope", "tag": "resources",
		})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("viewer POST status %d, want 403; resource write must require PermissionEdit: %s", rec.Code, rec.Body.String())
		}
		if _, ok := w.resources.get(httpSpace, "viewer-proj"); ok {
			t.Fatal("viewer POST stored a resource")
		}
		rec = w.do(t, "token-viewer", http.MethodPut, "/"+httpSpace+"/resource", map[string]any{
			"id": "proj", "title": "hacked", "tag": "resources",
		})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("viewer PUT status %d, want 403: %s", rec.Code, rec.Body.String())
		}
		if got, _ := w.resources.get(httpSpace, "proj"); got.Title != "Proj" {
			t.Fatal("viewer PUT changed the resource")
		}
		rec = w.do(t, "token-viewer", http.MethodDelete, "/"+httpSpace+"/resource/proj", nil)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("viewer DELETE status %d, want 403: %s", rec.Code, rec.Body.String())
		}
		if _, ok := w.resources.get(httpSpace, "proj"); !ok {
			t.Fatal("viewer DELETE removed the resource")
		}
		rec = w.do(t, "token-viewer", http.MethodGet, "/"+httpSpace+"/resource/list", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("viewer list after refused writes status %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("non_member", func(t *testing.T) {
		w := newHTTPWorld(t)
		for _, call := range []struct {
			method, path string
			body         any
		}{
			{http.MethodGet, "/" + httpSpace + "/resource/list", nil},
			{http.MethodPost, "/" + httpSpace + "/resource", map[string]any{"id": "x", "tag": "resources"}},
			{http.MethodPut, "/" + httpSpace + "/resource", map[string]any{"id": "x", "title": "x"}},
			{http.MethodDelete, "/" + httpSpace + "/resource/x", nil},
		} {
			rec := w.do(t, "token-outsider", call.method, call.path, call.body)
			if rec.Code != http.StatusForbidden && rec.Code != http.StatusUnauthorized {
				t.Fatalf("non-member %s %s status %d, want denial: %s", call.method, call.path, rec.Code, rec.Body.String())
			}
		}
	})
}

func TestHTTPResource_UpdateCycleStillAllowed(t *testing.T) {
	// MCP update forbids cycle. HTTP update still follows ResourceLogic and may change it.
	w := newHTTPWorld(t)
	w.resources.put(types.Resource{ID: "proj", SpaceID: httpSpace, Title: "Proj", Tag: "resources", Cycle: 1})
	rec := w.do(t, "token-editor", http.MethodPut, "/"+httpSpace+"/resource", map[string]any{
		"id": "proj", "title": "Proj", "tag": "resources", "description": "d", "cycle": 9,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP cycle update status %d: %s", rec.Code, rec.Body.String())
	}
	got, ok := w.resources.get(httpSpace, "proj")
	if !ok || got.Cycle != 9 {
		t.Fatalf("HTTP update stored cycle %+v, want 9", got)
	}
}

func TestHTTPResource_DeleteUnbindsKnowledge(t *testing.T) {
	// Plan default: unbind sets expired_at to 0. No confirm_cascade field is sent.
	const body = "KEEP-BODY-d2-unbind-9f3a"
	w := newHTTPWorld(t)
	w.resources.put(types.Resource{ID: "proj", SpaceID: httpSpace, Title: "Proj", Tag: "resources", Cycle: 4})
	w.seedKnowledge("k-proj", "editor", "proj", body, 9_999_999_999)
	w.chunks.put(types.KnowledgeChunk{ID: "c1", KnowledgeID: "k-proj", SpaceID: httpSpace, Chunk: "chunk-stays"})
	w.memories.put(types.Memory{ID: "mem-1", SpaceID: httpSpace, KnowledgeID: "k-proj", Title: "registered-memory"})

	rec := w.do(t, "token-editor", http.MethodDelete, "/"+httpSpace+"/resource/proj", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("editor delete status %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), body) {
		t.Fatalf("delete response included the knowledge body: %s", rec.Body.String())
	}
	got, err := w.knowledge.GetKnowledge(context.Background(), httpSpace, "k-proj")
	if err != nil || got == nil {
		t.Fatal("knowledge row was removed; D2 must keep the body and rebind resource to knowledge")
	}
	if got.Resource != types.DEFAULT_RESOURCE {
		t.Fatalf("resource = %q, want knowledge", got.Resource)
	}
	if w.plaintext(got.Content) != body {
		t.Fatal("delete rewrote the knowledge body")
	}
	if got.ExpiredAt != 0 {
		t.Fatalf("expired_at = %d, plan default for unbind onto the default category is 0", got.ExpiredAt)
	}
	if _, err := w.vectors.GetVector(context.Background(), httpSpace, "k-proj"); err != nil {
		t.Fatal("delete removed vectors")
	}
	if !w.chunks.hasKnowledge("k-proj") {
		t.Fatal("delete removed chunks")
	}
	if !w.memories.has(httpSpace, "mem-1") {
		t.Fatal("delete removed the registered memory")
	}
	if _, ok := w.resources.get(httpSpace, "proj"); ok {
		t.Fatal("resource row still exists")
	}
}

func TestHTTPResource_DeleteRejectsDefaultMemoryAndMissing(t *testing.T) {
	t.Run("default", func(t *testing.T) {
		w := newHTTPWorld(t)
		w.seedKnowledge("k-default", "editor", types.DEFAULT_RESOURCE, "stay-default", 0)
		rec := w.do(t, "token-editor", http.MethodDelete, "/"+httpSpace+"/resource/knowledge", nil)
		if rec.Code == http.StatusOK {
			t.Fatalf("DELETE of the virtual default category succeeded: %s", rec.Body.String())
		}
		got, err := w.knowledge.GetKnowledge(context.Background(), httpSpace, "k-default")
		if err != nil || got == nil || got.Resource != types.DEFAULT_RESOURCE || w.plaintext(got.Content) != "stay-default" {
			t.Fatal("refused default delete removed or changed its knowledge")
		}
	})
	t.Run("memory", func(t *testing.T) {
		w := newHTTPWorld(t)
		w.seedKnowledge("k-mem", "editor", types.MEMORY_BACKING_RESOURCE, "SECRET_MEMORY_BACKING", 0)
		rec := w.do(t, "token-editor", http.MethodDelete, "/"+httpSpace+"/resource/"+types.MEMORY_BACKING_RESOURCE, nil)
		if rec.Code == http.StatusOK {
			t.Fatal("DELETE __memory__ succeeded")
		}
		if strings.Contains(rec.Body.String(), "SECRET_MEMORY_BACKING") || leaksHTTPBacking(rec.Body.String()) {
			t.Fatalf("response leaked the backing store or body: %s", rec.Body.String())
		}
		got, err := w.knowledge.GetKnowledge(context.Background(), httpSpace, "k-mem")
		if err != nil || got == nil || w.plaintext(got.Content) != "SECRET_MEMORY_BACKING" {
			t.Fatal("refused __memory__ delete removed or changed the backing knowledge")
		}
	})
	t.Run("missing", func(t *testing.T) {
		w := newHTTPWorld(t)
		rec := w.do(t, "token-editor", http.MethodDelete, "/"+httpSpace+"/resource/missing-res", nil)
		if rec.Code == http.StatusOK {
			t.Fatalf("DELETE missing resource succeeded: %s", rec.Body.String())
		}
	})
}

func TestHTTPKnowledge_AllowsDefaultAndExistingResource(t *testing.T) {
	w := newHTTPWorld(t)
	w.resources.put(types.Resource{ID: "diary", SpaceID: httpSpace, Title: "Diary", Tag: "resources"})
	for _, resource := range []any{"", "knowledge", "diary"} {
		body := map[string]any{
			"content": "hello", "content_type": "markdown", "async": true,
		}
		if resource != "" {
			body["resource"] = resource
		}
		rec := w.do(t, "token-editor", http.MethodPost, "/"+httpSpace+"/knowledge", body)
		if rec.Code != http.StatusOK {
			t.Fatalf("create resource %v status %d: %s", resource, rec.Code, rec.Body.String())
		}
	}
}

func TestHTTPKnowledge_RejectsUnknownAndMemoryResource(t *testing.T) {
	for _, resource := range []string{"missing-res", types.MEMORY_BACKING_RESOURCE} {
		resource := resource
		t.Run("create_"+resource, func(t *testing.T) {
			w := newHTTPWorld(t)
			before := w.knowledge.count()
			rec := w.do(t, "token-editor", http.MethodPost, "/"+httpSpace+"/knowledge", map[string]any{
				"content": "nope", "content_type": "markdown", "async": true, "resource": resource,
			})
			if rec.Code == http.StatusOK {
				t.Fatalf("HTTP create accepted resource %s: %s", resource, rec.Body.String())
			}
			if w.knowledge.count() != before {
				t.Fatalf("rejected HTTP create stored a row for %s", resource)
			}
			if leaksHTTPBacking(rec.Body.String()) {
				t.Fatalf("error leaked the backing store: %s", rec.Body.String())
			}
		})
	}

	t.Run("update_memory", func(t *testing.T) {
		w := newHTTPWorld(t)
		w.seedKnowledge("k1", "editor", types.DEFAULT_RESOURCE, "body", 0)
		rec := w.do(t, "token-editor", http.MethodPut, "/"+httpSpace+"/knowledge", map[string]any{
			"id": "k1", "resource": types.MEMORY_BACKING_RESOURCE,
		})
		if rec.Code == http.StatusOK {
			t.Fatal("HTTP update accepted resource __memory__")
		}
		if leaksHTTPBacking(rec.Body.String()) {
			t.Fatalf("error leaked the backing store: %s", rec.Body.String())
		}
		if w.knowledge.mustGet(httpSpace, "k1").Resource == types.MEMORY_BACKING_RESOURCE {
			t.Fatal("rejected HTTP update wrote __memory__")
		}
	})

	t.Run("update_missing", func(t *testing.T) {
		w := newHTTPWorld(t)
		w.seedKnowledge("k1", "editor", types.DEFAULT_RESOURCE, "body", 0)
		rec := w.do(t, "token-editor", http.MethodPut, "/"+httpSpace+"/knowledge", map[string]any{
			"id": "k1", "resource": "missing-res",
		})
		if rec.Code == http.StatusOK {
			t.Fatal("HTTP update accepted a nonexistent resource")
		}
		if w.knowledge.mustGet(httpSpace, "k1").Resource != types.DEFAULT_RESOURCE {
			t.Fatal("rejected HTTP update changed the resource")
		}
	})
}

func TestHTTPKnowledge_GhostReadAndTitleUpdateStay(t *testing.T) {
	w := newHTTPWorld(t)
	w.seedKnowledge("k-ghost", "editor", "ghost-res", "ghost body", 0)
	row := w.knowledge.mustGet(httpSpace, "k-ghost")
	row.Title = "ghost-title-token"
	w.knowledge.put(*row)

	rec := w.do(t, "token-viewer", http.MethodGet, "/"+httpSpace+"/knowledge/list?page=1&pagesize=20&keywords=ghost-title-token", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "ghost-res") {
		t.Fatalf("list/search did not return the ghost resource string: %d %s", rec.Code, rec.Body.String())
	}

	rec = w.do(t, "token-editor", http.MethodPut, "/"+httpSpace+"/knowledge", map[string]any{
		"id": "k-ghost", "title": "renamed ghost",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("title-only update of a ghost resource was rejected: %d %s", rec.Code, rec.Body.String())
	}
	if got := w.knowledge.mustGet(httpSpace, "k-ghost"); got.Resource != "ghost-res" || got.Title != "renamed ghost" {
		t.Fatalf("title-only update changed the ghost binding: %+v", got)
	}
}

func TestHTTPKnowledge_ExplicitGhostWriteRejected(t *testing.T) {
	w := newHTTPWorld(t)
	w.seedKnowledge("k-ghost", "editor", "ghost-res", "ghost body", 0)
	rec := w.do(t, "token-editor", http.MethodPut, "/"+httpSpace+"/knowledge", map[string]any{
		"id": "k-ghost", "resource": "ghost-res",
	})
	if rec.Code == http.StatusOK {
		t.Fatal("HTTP update explicitly wrote a ghost resource id")
	}
	if w.knowledge.mustGet(httpSpace, "k-ghost").Resource != "ghost-res" {
		t.Fatal("rejected explicit ghost write changed the row")
	}
}

func leaksHTTPBacking(msg string) bool {
	lower := strings.ToLower(msg)
	for _, bad := range []string{"quka_memory", "backing store", "backing resource", "memory store", "vector store", "quka_resource", "knowledge_chunk", "registered memor"} {
		if strings.Contains(lower, bad) {
			return true
		}
	}
	return false
}

const (
	httpAppID  = "test-app"
	httpSpace  = "space-http"
	httpEncKey = "0123456789abcdef0123456789abcdef"
)

type httpWorld struct {
	t         *testing.T
	core      *core.Core
	srv       *httptest.Server
	knowledge *httpKnowledge
	vectors   *httpVectors
	resources *httpResources
	chunks    *httpChunks
	memories  *httpMemories
	members   *httpMembers
}

func newHTTPWorld(t *testing.T) *httpWorld {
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

	knowledge := newHTTPKnowledge()
	vectors := newHTTPVectors()
	resources := newHTTPResources()
	chunks := newHTTPChunks()
	memories := newHTTPMemories()
	users := newHTTPUsers()
	tokens := newHTTPTokens()
	members := newHTTPMembers()
	c := &core.Core{}
	c.Plugins = &httpPlugin{appid: httpAppID, key: httpEncKey}
	provider := &sqlstore.Provider{}
	installHTTPTx(provider)
	setHTTPUnexported(provider, "stores", &sqlstore.Stores{
		KnowledgeStore:      knowledge,
		VectorStore:         vectors,
		ResourceStore:       resources,
		KnowledgeChunkStore: chunks,
		MemoryStore:         memories,
		MemoryBindingStore:  httpBindings{},
		MemoryEdgeStore:     httpEdges{},
		UserStore:           users,
		AccessTokenStore:    tokens,
		UserSpaceStore:      members,
	})
	setHTTPUnexported(c, "stores", func() *sqlstore.Provider { return provider })
	setHTTPUnexported(c, "srv", srv.SetupSrvs())

	engine := gin.New()
	setupHttpRouter(&handler.HttpSrv{Core: c, Engine: engine})
	server := httptest.NewServer(engine)
	t.Cleanup(server.Close)
	w := &httpWorld{t: t, core: c, srv: server, knowledge: knowledge, vectors: vectors, resources: resources, chunks: chunks, memories: memories, members: members}
	for _, actor := range []struct{ id, role string }{
		{"chief", srv.RoleChief},
		{"admin", srv.RoleAdmin},
		{"editor", srv.RoleEditor},
		{"viewer", srv.RoleViewer},
	} {
		users.put(&types.User{ID: actor.id, Appid: httpAppID, Name: actor.id, PlanID: "pro"})
		tokens.put(&types.AccessToken{Appid: httpAppID, UserID: actor.id, Token: "token-" + actor.id, ExpiresAt: time.Now().Add(time.Hour).Unix()})
		members.put(&types.UserSpace{UserID: actor.id, SpaceID: httpSpace, Role: actor.role})
	}
	users.put(&types.User{ID: "outsider", Appid: httpAppID, Name: "outsider", PlanID: "pro"})
	tokens.put(&types.AccessToken{Appid: httpAppID, UserID: "outsider", Token: "token-outsider", ExpiresAt: time.Now().Add(time.Hour).Unix()})
	return w
}

func (w *httpWorld) do(t *testing.T, token, method, path string, body any) *httptest.ResponseRecorder {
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
	req.Header.Set("X-Access-Token", token)
	req.Header.Set("Content-Type", "application/json")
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

func (w *httpWorld) seedKnowledge(id, userID, resource, plain string, expiredAt int64) {
	w.t.Helper()
	enc, err := w.core.EncryptData([]byte(plain))
	if err != nil {
		w.t.Fatal(err)
	}
	w.knowledge.put(types.Knowledge{
		ID: id, SpaceID: httpSpace, UserID: userID, Resource: resource, Title: "title-" + id,
		Content: types.KnowledgeContent(enc), ContentType: types.KNOWLEDGE_CONTENT_TYPE_MARKDOWN,
		Stage: types.KNOWLEDGE_STAGE_DONE, ExpiredAt: expiredAt,
	})
	if resource != types.MEMORY_BACKING_RESOURCE {
		w.vectors.seed(httpSpace, id, userID, resource)
	}
}

func (w *httpWorld) plaintext(content types.KnowledgeContent) string {
	w.t.Helper()
	plain, err := w.core.DecryptData([]byte(content))
	if err != nil {
		w.t.Fatal(err)
	}
	return string(plain)
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found")
		}
		dir = parent
	}
}

type httpPlugin struct{ appid, key string }

func (p *httpPlugin) Name() string             { return "contract" }
func (p *httpPlugin) Install(*core.Core) error { return nil }
func (p *httpPlugin) DefaultAppid() string     { return p.appid }
func (p *httpPlugin) TryLock(context.Context, string) (bool, error) {
	return true, nil
}
func (p *httpPlugin) UseLimiter(*gin.Context, string, string, ...core.LimitOption) core.Limiter {
	return allowLimiter{}
}
func (p *httpPlugin) FileStorage() core.FileStorage { return nil }
func (p *httpPlugin) CreateUserDefaultPlan(context.Context, string, string) (string, error) {
	return "pro", nil
}
func (p *httpPlugin) AIChatLogic(string) core.AIChatLogic { return nil }
func (p *httpPlugin) GetChatSessionSeqID(context.Context, string, string) (int64, error) {
	return 1, nil
}
func (p *httpPlugin) GenMessageID() string { return "msg" }
func (p *httpPlugin) EncryptData(data []byte) ([]byte, error) {
	return utils.EncryptCFB(data, []byte(p.key))
}
func (p *httpPlugin) DecryptData(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return []byte{}, nil
	}
	return utils.DecryptCFB(data, []byte(p.key))
}
func (p *httpPlugin) DeleteSpace(context.Context, string) error { return nil }
func (p *httpPlugin) Rerank(string, []*types.Knowledge) ([]*types.Knowledge, *ai.Usage, error) {
	return nil, nil, nil
}
func (p *httpPlugin) AppendKnowledgeContentToDocs(docs []*types.PassageInfo, _ []*types.Knowledge) ([]*types.PassageInfo, error) {
	return docs, nil
}

type allowLimiter struct{}

func (allowLimiter) Allow() bool { return true }

func setHTTPUnexported(target any, name string, value any) {
	rv := reflect.ValueOf(target)
	if rv.Kind() != reflect.Pointer || rv.IsNil() {
		panic("setHTTPUnexported target must be a non-nil pointer")
	}
	elem := rv.Elem()
	field, ok := elem.Type().FieldByName(name)
	if !ok {
		panic("missing field " + name)
	}
	reflect.NewAt(field.Type, unsafe.Add(unsafe.Pointer(elem.UnsafeAddr()), field.Offset)).Elem().Set(reflect.ValueOf(value))
}

func installHTTPTx(provider *sqlstore.Provider) {
	db, err := sql.Open("quka-http-tx", "")
	if err != nil {
		panic(err)
	}
	sp := &pkgsql.SqlProvider{}
	setHTTPUnexported(sp, "master", sqlx.NewDb(db, "quka-http-tx"))
	setHTTPUnexported(provider, "SqlProvider", sp)
}

type httpTxDriver struct{}

func (httpTxDriver) Open(string) (driver.Conn, error) { return httpTxConn{}, nil }

type httpTxConn struct{}

func (httpTxConn) Prepare(string) (driver.Stmt, error) { return httpTxStmt{}, nil }
func (httpTxConn) Close() error                        { return nil }
func (httpTxConn) Begin() (driver.Tx, error)           { return httpTx{}, nil }
func (httpTxConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return httpTx{}, nil
}

type httpTx struct{}

func (httpTx) Commit() error   { return nil }
func (httpTx) Rollback() error { return nil }

type httpTxStmt struct{}

func (httpTxStmt) Close() error  { return nil }
func (httpTxStmt) NumInput() int { return -1 }
func (httpTxStmt) Exec([]driver.Value) (driver.Result, error) {
	return driver.RowsAffected(0), nil
}
func (httpTxStmt) Query([]driver.Value) (driver.Rows, error) { return nil, sql.ErrNoRows }

type httpResources struct {
	mu   sync.Mutex
	rows map[string]*types.Resource
}

func newHTTPResources() *httpResources {
	return &httpResources{rows: map[string]*types.Resource{}}
}
func (s *httpResources) put(row types.Resource) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := row
	s.rows[row.SpaceID+"\x00"+row.ID] = &cp
}
func (s *httpResources) get(spaceID, id string) (types.Resource, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.rows[spaceID+"\x00"+id]
	if row == nil {
		return types.Resource{}, false
	}
	return *row, true
}
func (s *httpResources) GetTable(...interface{}) string { return "resource" }
func (s *httpResources) Create(_ context.Context, data types.Resource) error {
	s.put(data)
	return nil
}
func (s *httpResources) GetResource(_ context.Context, spaceID, id string) (*types.Resource, error) {
	row, ok := s.get(spaceID, id)
	if !ok {
		return nil, sql.ErrNoRows
	}
	return &row, nil
}
func (s *httpResources) Update(_ context.Context, spaceID, id, title, desc, tag string, cycle int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.rows[spaceID+"\x00"+id]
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
func (s *httpResources) Delete(_ context.Context, spaceID, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.rows, spaceID+"\x00"+id)
	return nil
}
func (s *httpResources) DeleteAll(context.Context, string) error { return nil }
func (s *httpResources) ListResources(_ context.Context, spaceID string, _, _ uint64) ([]types.Resource, error) {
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
func (s *httpResources) ListUserResources(context.Context, string, uint64, uint64) ([]types.Resource, error) {
	return nil, nil
}

type httpKnowledge struct {
	mu   sync.Mutex
	rows map[string]*types.Knowledge
}

func newHTTPKnowledge() *httpKnowledge {
	return &httpKnowledge{rows: map[string]*types.Knowledge{}}
}
func (s *httpKnowledge) put(row types.Knowledge) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := row
	cp.Content = append(types.KnowledgeContent(nil), row.Content...)
	cp.Tags = append(pq.StringArray(nil), row.Tags...)
	s.rows[row.SpaceID+"\x00"+row.ID] = &cp
}
func (s *httpKnowledge) mustGet(spaceID, id string) *types.Knowledge {
	row, err := s.GetKnowledge(context.Background(), spaceID, id)
	if err != nil {
		panic(err)
	}
	return row
}
func (s *httpKnowledge) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.rows)
}
func (s *httpKnowledge) GetTable(...interface{}) string { return "knowledge" }
func (s *httpKnowledge) Create(_ context.Context, data types.Knowledge) error {
	s.put(data)
	return nil
}
func (s *httpKnowledge) BatchCreate(context.Context, []*types.Knowledge) error {
	return nil
}
func (s *httpKnowledge) GetKnowledge(_ context.Context, spaceID, id string) (*types.Knowledge, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.rows[spaceID+"\x00"+id]
	if row == nil {
		return nil, sql.ErrNoRows
	}
	cp := *row
	cp.Content = append(types.KnowledgeContent(nil), row.Content...)
	return &cp, nil
}
func (s *httpKnowledge) GetByRelDocID(context.Context, string, string) (*types.Knowledge, error) {
	return nil, sql.ErrNoRows
}
func (s *httpKnowledge) BatchGetByRelDocIDs(context.Context, string, []string) (map[string]*types.Knowledge, error) {
	return map[string]*types.Knowledge{}, nil
}
func (s *httpKnowledge) Update(_ context.Context, spaceID, id string, data types.UpdateKnowledgeArgs) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.rows[spaceID+"\x00"+id]
	if row == nil {
		return sql.ErrNoRows
	}
	if data.Title != "" {
		row.Title = data.Title
	}
	if data.Resource != "" {
		row.Resource = data.Resource
	}
	if len(data.Content) > 0 {
		row.Content = append(types.KnowledgeContent(nil), data.Content...)
	}
	return nil
}
func (s *httpKnowledge) Delete(context.Context, string, string) error { return nil }
func (s *httpKnowledge) DeleteAll(context.Context, string) error      { return nil }
func (s *httpKnowledge) BatchDelete(_ context.Context, ids []string) error {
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
func (s *httpKnowledge) ListKnowledges(_ context.Context, opts types.GetKnowledgeOptions, _, _ uint64) ([]*types.Knowledge, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*types.Knowledge
	for _, row := range s.rows {
		if opts.SpaceID != "" && row.SpaceID != opts.SpaceID {
			continue
		}
		if opts.Resource != nil && len(opts.Resource.Include) > 0 {
			found := false
			for _, id := range opts.Resource.Include {
				if row.Resource == id {
					found = true
				}
			}
			if !found {
				continue
			}
		}
		if opts.Resource != nil {
			skip := false
			for _, id := range opts.Resource.Exclude {
				if row.Resource == id {
					skip = true
				}
			}
			if skip {
				continue
			}
		}
		if opts.Keywords != "" && !strings.Contains(row.Title, opts.Keywords) {
			continue
		}
		cp := *row
		out = append(out, &cp)
	}
	return out, nil
}
func (s *httpKnowledge) ListKnowledgeIDs(ctx context.Context, opts types.GetKnowledgeOptions, page, pageSize uint64) ([]string, error) {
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
func (s *httpKnowledge) Total(ctx context.Context, opts types.GetKnowledgeOptions) (uint64, error) {
	list, err := s.ListKnowledges(ctx, opts, 0, 0)
	return uint64(len(list)), err
}
func (s *httpKnowledge) ListLiteKnowledges(context.Context, types.GetKnowledgeOptions, uint64, uint64) ([]*types.KnowledgeLite, error) {
	return nil, nil
}
func (s *httpKnowledge) FinishedStageSummarize(context.Context, string, string, ai.ChunkResult) error {
	return nil
}
func (s *httpKnowledge) FinishedStageEmbedding(context.Context, string, string) error { return nil }
func (s *httpKnowledge) SetRetryTimes(context.Context, string, string, int) error     { return nil }
func (s *httpKnowledge) ListProcessingKnowledges(context.Context, int, uint64, uint64) ([]types.Knowledge, error) {
	return nil, nil
}
func (s *httpKnowledge) ListFailedKnowledges(context.Context, types.KnowledgeStage, int, uint64, uint64) ([]types.Knowledge, error) {
	return nil, nil
}
func (s *httpKnowledge) UpdateExpiredAt(_ context.Context, knowledgeID string, expiredAt int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, row := range s.rows {
		if row.ID == knowledgeID {
			row.ExpiredAt = expiredAt
		}
	}
	return nil
}

type httpVectors struct {
	mu   sync.Mutex
	rows map[string]string
}

func newHTTPVectors() *httpVectors { return &httpVectors{rows: map[string]string{}} }
func (s *httpVectors) seed(spaceID, knowledgeID, userID, resource string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows[spaceID+"\x00"+knowledgeID] = userID + "\x00" + resource
}
func (s *httpVectors) GetTable(...interface{}) string                    { return "vector" }
func (s *httpVectors) Create(context.Context, types.Vector) error        { return nil }
func (s *httpVectors) BatchCreate(context.Context, []types.Vector) error { return nil }
func (s *httpVectors) GetVector(_ context.Context, spaceID, knowledgeID string) (*types.Vector, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.rows[spaceID+"\x00"+knowledgeID]; !ok {
		return nil, sql.ErrNoRows
	}
	return &types.Vector{ID: knowledgeID + "-vec", SpaceID: spaceID, KnowledgeID: knowledgeID}, nil
}
func (s *httpVectors) Update(context.Context, string, string, string, pgvector.Vector) error {
	return nil
}
func (s *httpVectors) Delete(context.Context, string, string, string) error { return nil }
func (s *httpVectors) BatchDelete(context.Context, string, []string) error  { return nil }
func (s *httpVectors) DeleteAll(context.Context, string) error              { return nil }
func (s *httpVectors) DeleteByResource(_ context.Context, spaceID, resource string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	suffix := "\x00" + resource
	for key, val := range s.rows {
		if strings.HasPrefix(key, spaceID+"\x00") && strings.HasSuffix(val, suffix) {
			delete(s.rows, key)
		}
	}
	return nil
}
func (s *httpVectors) ListVectors(context.Context, types.GetVectorsOptions, uint64, uint64) ([]types.Vector, error) {
	return nil, nil
}
func (s *httpVectors) Query(context.Context, types.GetVectorsOptions, pgvector.Vector, uint64) ([]types.QueryResult, error) {
	return nil, nil
}

type httpChunks struct {
	mu   sync.Mutex
	rows map[string]*types.KnowledgeChunk
}

func newHTTPChunks() *httpChunks { return &httpChunks{rows: map[string]*types.KnowledgeChunk{}} }
func (s *httpChunks) put(row types.KnowledgeChunk) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := row
	s.rows[row.ID] = &cp
}
func (s *httpChunks) hasKnowledge(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, row := range s.rows {
		if row.KnowledgeID == id {
			return true
		}
	}
	return false
}
func (s *httpChunks) GetTable(...interface{}) string                     { return "chunk" }
func (s *httpChunks) Create(context.Context, types.KnowledgeChunk) error { return nil }
func (s *httpChunks) BatchCreate(context.Context, []*types.KnowledgeChunk) error {
	return nil
}
func (s *httpChunks) Get(context.Context, string, string, string) (*types.KnowledgeChunk, error) {
	return nil, sql.ErrNoRows
}
func (s *httpChunks) Update(context.Context, string, string, string, string) error { return nil }
func (s *httpChunks) Delete(context.Context, string, string, string) error         { return nil }
func (s *httpChunks) DeleteAll(context.Context, string) error                      { return nil }
func (s *httpChunks) BatchDelete(context.Context, string, string) error            { return nil }
func (s *httpChunks) BatchDeleteByIDs(_ context.Context, knowledgeIDs []string) error {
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
func (s *httpChunks) List(context.Context, string, string) ([]types.KnowledgeChunk, error) {
	return nil, nil
}

type httpMemories struct {
	mu   sync.Mutex
	rows map[string]*types.Memory
}

func newHTTPMemories() *httpMemories { return &httpMemories{rows: map[string]*types.Memory{}} }
func (s *httpMemories) put(row types.Memory) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := row
	s.rows[row.SpaceID+"\x00"+row.ID] = &cp
}
func (s *httpMemories) has(spaceID, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rows[spaceID+"\x00"+id] != nil
}
func (s *httpMemories) GetTable(...interface{}) string             { return "memory" }
func (s *httpMemories) Create(context.Context, types.Memory) error { return nil }
func (s *httpMemories) Get(context.Context, string, string) (*types.Memory, error) {
	return nil, sql.ErrNoRows
}
func (s *httpMemories) GetByKnowledgeID(context.Context, string, string) (*types.Memory, error) {
	return nil, sql.ErrNoRows
}
func (s *httpMemories) Update(context.Context, string, string, types.UpdateMemoryArgs) error {
	return nil
}
func (s *httpMemories) Delete(context.Context, string, string) error { return nil }
func (s *httpMemories) DeleteByIDs(_ context.Context, spaceID string, ids []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		delete(s.rows, spaceID+"\x00"+id)
	}
	return nil
}
func (s *httpMemories) DeleteAll(context.Context, string) error { return nil }
func (s *httpMemories) List(_ context.Context, opts types.GetMemoryOptions, _, _ uint64) ([]types.Memory, error) {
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
func (s *httpMemories) Total(ctx context.Context, opts types.GetMemoryOptions) (uint64, error) {
	list, err := s.List(ctx, opts, 0, 0)
	return uint64(len(list)), err
}

type httpBindings struct{}

func (httpBindings) GetTable(...interface{}) string                    { return "binding" }
func (httpBindings) Create(context.Context, types.MemoryBinding) error { return nil }
func (httpBindings) Update(context.Context, string, string, types.MemoryBinding) error {
	return nil
}
func (httpBindings) Delete(context.Context, string, string) error { return nil }
func (httpBindings) DeleteByMemoryIDs(context.Context, string, []string) error {
	return nil
}
func (httpBindings) DeleteAll(context.Context, string) error { return nil }
func (httpBindings) List(context.Context, types.GetMemoryBindingOptions, uint64, uint64) ([]types.MemoryBinding, error) {
	return nil, nil
}

type httpEdges struct{}

func (httpEdges) GetTable(...interface{}) string                 { return "edge" }
func (httpEdges) Create(context.Context, types.MemoryEdge) error { return nil }
func (httpEdges) Delete(context.Context, string, string) error   { return nil }
func (httpEdges) DeleteByMemoryIDs(context.Context, string, []string) error {
	return nil
}
func (httpEdges) DeleteAll(context.Context, string) error { return nil }
func (httpEdges) List(context.Context, types.GetMemoryEdgeOptions, uint64, uint64) ([]types.MemoryEdge, error) {
	return nil, nil
}

type httpUsers struct {
	mu   sync.Mutex
	rows map[string]*types.User
}

func newHTTPUsers() *httpUsers { return &httpUsers{rows: map[string]*types.User{}} }
func (s *httpUsers) put(row *types.User) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *row
	s.rows[row.Appid+"\x00"+row.ID] = &cp
}
func (s *httpUsers) GetTable(...interface{}) string           { return "user" }
func (s *httpUsers) Create(context.Context, types.User) error { return nil }
func (s *httpUsers) GetUser(_ context.Context, appid, id string) (*types.User, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.rows[appid+"\x00"+id]
	if row == nil {
		return nil, sql.ErrNoRows
	}
	cp := *row
	return &cp, nil
}
func (s *httpUsers) GetByEmail(context.Context, string, string) (*types.User, error) {
	return nil, sql.ErrNoRows
}
func (s *httpUsers) UpdateUserProfile(context.Context, string, string, string, string, string) error {
	return nil
}
func (s *httpUsers) UpdateUserPassword(context.Context, string, string, string, string) error {
	return nil
}
func (s *httpUsers) Delete(context.Context, string, string) error { return nil }
func (s *httpUsers) ListUsers(context.Context, types.ListUserOptions, uint64, uint64) ([]types.User, error) {
	return nil, nil
}
func (s *httpUsers) Total(context.Context, types.ListUserOptions) (int64, error) { return 0, nil }
func (s *httpUsers) ListUsersWithGlobalRole(context.Context, types.ListUserOptions, string, uint64, uint64) ([]types.UserWithRole, error) {
	return nil, nil
}
func (s *httpUsers) TotalWithGlobalRole(context.Context, types.ListUserOptions, string) (int64, error) {
	return 0, nil
}
func (s *httpUsers) UpdateUserPlan(context.Context, string, string, string) error { return nil }
func (s *httpUsers) BatchUpdateUserPlan(context.Context, string, []string, string) error {
	return nil
}

type httpTokens struct {
	mu   sync.Mutex
	rows map[string]*types.AccessToken
}

func newHTTPTokens() *httpTokens { return &httpTokens{rows: map[string]*types.AccessToken{}} }
func (s *httpTokens) put(row *types.AccessToken) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *row
	s.rows[row.Appid+"\x00"+row.Token] = &cp
}
func (s *httpTokens) GetTable(...interface{}) string                  { return "token" }
func (s *httpTokens) Create(context.Context, types.AccessToken) error { return nil }
func (s *httpTokens) GetAccessToken(_ context.Context, appid, token string) (*types.AccessToken, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.rows[appid+"\x00"+token]
	if row == nil {
		return nil, sql.ErrNoRows
	}
	cp := *row
	return &cp, nil
}
func (s *httpTokens) Delete(context.Context, string, string, int64) error { return nil }
func (s *httpTokens) Deletes(context.Context, string, string, []int64) error {
	return nil
}
func (s *httpTokens) ListAccessTokens(context.Context, string, string, uint64, uint64) ([]types.AccessToken, error) {
	return nil, nil
}
func (s *httpTokens) ClearUserTokens(context.Context, string, string) error { return nil }
func (s *httpTokens) Total(context.Context, string, string) (int64, error)  { return 0, nil }

type httpMembers struct {
	mu   sync.Mutex
	rows map[string]*types.UserSpace
}

func newHTTPMembers() *httpMembers { return &httpMembers{rows: map[string]*types.UserSpace{}} }
func (s *httpMembers) put(row *types.UserSpace) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *row
	s.rows[row.UserID+"\x00"+row.SpaceID] = &cp
}
func (s *httpMembers) GetTable(...interface{}) string                { return "user_space" }
func (s *httpMembers) Create(context.Context, types.UserSpace) error { return nil }
func (s *httpMembers) GetUserSpaceRole(_ context.Context, userID, spaceID string) (*types.UserSpace, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.rows[userID+"\x00"+spaceID]
	if row == nil {
		return nil, sql.ErrNoRows
	}
	cp := *row
	return &cp, nil
}
func (s *httpMembers) GetSpaceChief(context.Context, string) (*types.UserSpace, error) {
	return nil, sql.ErrNoRows
}
func (s *httpMembers) Update(context.Context, string, string, string) error { return nil }
func (s *httpMembers) List(context.Context, types.ListUserSpaceOptions, uint64, uint64) ([]types.UserSpace, error) {
	return nil, nil
}
func (s *httpMembers) Total(context.Context, types.ListUserSpaceOptions) (int64, error) {
	return 0, nil
}
func (s *httpMembers) Delete(context.Context, string, string) error { return nil }
func (s *httpMembers) DeleteAll(context.Context, string) error      { return nil }
func (s *httpMembers) ListSpaceUsers(context.Context, string) ([]string, error) {
	return nil, nil
}
