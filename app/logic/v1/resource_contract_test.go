package v1_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"
	"sync"
	"testing"

	"github.com/jmoiron/sqlx"

	"github.com/quka-ai/quka-ai/app/core"
	"github.com/quka-ai/quka-ai/app/core/srv"
	v1 "github.com/quka-ai/quka-ai/app/logic/v1"
	"github.com/quka-ai/quka-ai/app/store/sqlstore"
	"github.com/quka-ai/quka-ai/pkg/errors"
	"github.com/quka-ai/quka-ai/pkg/security"
	pkgsql "github.com/quka-ai/quka-ai/pkg/sqlstore"
	"github.com/quka-ai/quka-ai/pkg/types"
)

func init() {
	sql.Register("quka-logic-tx", logicTxDriver{})
}

// Contract tests for the approved resource work.
// KnowledgeLogic must reject a nonexistent non-default resource on create and
// on an explicit rebind, for HTTP and MCP alike. Reads still return ghost
// resource strings. Delete is D2: rebind knowledge to "knowledge", keep the
// body, vectors, chunks, and registered memories. These tests do not add
// production behavior.

func TestKnowledgeLogic_DefaultResourceNeedsNoRow(t *testing.T) {
	for _, resource := range []string{"", types.DEFAULT_RESOURCE} {
		resource := resource
		t.Run(resource, func(t *testing.T) {
			w := newResourceWorld(t)
			id, err := w.knowledgeLogic("author").InsertContentAsync(
				w.space, resource, types.KnowledgeKind("text"),
				types.KnowledgeContent("default body"), types.KNOWLEDGE_CONTENT_TYPE_MARKDOWN,
			)
			if err != nil {
				t.Fatalf("binding %q returned %v; the virtual default category is not a table row", resource, err)
			}
			got := w.knowledge.mustGet(w.space, id)
			if got.Resource != types.DEFAULT_RESOURCE {
				t.Fatalf("stored resource = %q, want %s", got.Resource, types.DEFAULT_RESOURCE)
			}
			if _, ok := w.resources.get(w.space, types.DEFAULT_RESOURCE); ok {
				t.Fatal("binding to the default category created a quka_resource row")
			}
		})
	}
}

func TestKnowledgeLogic_RejectsUnknownResourceOnCreateAndUpdate(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		w := newResourceWorld(t)
		_, err := w.knowledgeLogic("author").InsertContentAsync(
			w.space, "missing-res", types.KnowledgeKind("text"),
			types.KnowledgeContent("should not land"), types.KNOWLEDGE_CONTENT_TYPE_MARKDOWN,
		)
		if err == nil {
			t.Fatal("create bound a nonexistent non-default resource; KnowledgeLogic must reject it")
		}
		if w.knowledge.countResource(w.space, "missing-res") != 0 {
			t.Fatal("rejected create still stored a knowledge row on the missing resource")
		}
		if !resourceClientError(err) || leaksBackingStore(err.Error()) {
			t.Fatalf("unknown resource error = %v, want a clear not-found/invalid resource error", err)
		}
	})

	t.Run("update", func(t *testing.T) {
		w := newResourceWorld(t)
		w.seedKnowledge("k1", "author", types.DEFAULT_RESOURCE, "body", 0)
		err := w.knowledgeLogic("author").Update(w.space, "k1", types.UpdateKnowledgeArgs{Resource: "missing-res"})
		if err == nil {
			t.Fatal("update rebound knowledge onto a nonexistent resource")
		}
		got := w.knowledge.mustGet(w.space, "k1")
		if got.Resource != types.DEFAULT_RESOURCE || w.plaintext(got.Content) != "body" {
			t.Fatal("rejected rebind changed the knowledge")
		}
		if !resourceClientError(err) || leaksBackingStore(err.Error()) {
			t.Fatalf("unknown resource error = %v, want a clear not-found/invalid resource error", err)
		}
	})
}

func TestKnowledgeLogic_RejectsMemoryResourceWithoutStoreLeak(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		w := newResourceWorld(t)
		_, err := w.knowledgeLogic("author").InsertContentAsync(
			w.space, types.MEMORY_BACKING_RESOURCE, types.KnowledgeKind("text"),
			types.KnowledgeContent("nope"), types.KNOWLEDGE_CONTENT_TYPE_MARKDOWN,
		)
		if err == nil {
			t.Fatal("create accepted resource __memory__")
		}
		if w.knowledge.countResource(w.space, types.MEMORY_BACKING_RESOURCE) != 0 {
			t.Fatal("rejected __memory__ create stored a row")
		}
		if leaksBackingStore(err.Error()) || !resourceClientError(err) {
			t.Fatalf("error = %v, want not allowed/not found without describing the backing store", err)
		}
	})

	t.Run("update", func(t *testing.T) {
		w := newResourceWorld(t)
		w.seedKnowledge("k1", "author", types.DEFAULT_RESOURCE, "body", 0)
		err := w.knowledgeLogic("author").Update(w.space, "k1", types.UpdateKnowledgeArgs{Resource: types.MEMORY_BACKING_RESOURCE})
		if err == nil {
			t.Fatal("update accepted resource __memory__")
		}
		if leaksBackingStore(err.Error()) {
			t.Fatalf("update error leaked the backing store: %v", err)
		}
		got := w.knowledge.mustGet(w.space, "k1")
		if got.Resource == types.MEMORY_BACKING_RESOURCE {
			t.Fatal("rejected update still wrote __memory__")
		}
	})
}

func TestKnowledgeLogic_GhostReadListAndUnchangedUpdate(t *testing.T) {
	w := newResourceWorld(t)
	const ghost = "ghost-res"
	w.seedKnowledge("k-ghost", "author", ghost, "ghost body", 0)
	w.knowledge.mustGet(w.space, "k-ghost").Title = ""
	// Title is what list keywords match. Set it on the stored row.
	stored := w.knowledge.mustGet(w.space, "k-ghost")
	stored.Title = "ghost-title-token"
	w.knowledge.put(*stored)

	got, err := w.knowledgeLogic("author").GetKnowledge(w.space, "k-ghost")
	if err != nil {
		t.Fatalf("get of a ghost resource returned %v; reads must still return the entry", err)
	}
	if got.Resource != ghost || string(got.Content) != "ghost body" {
		t.Fatalf("get rewrote the ghost entry: resource %q content %q", got.Resource, got.Content)
	}

	list, _, err := w.knowledgeLogic("author").ListUserKnowledges(w.space, "ghost-title-token", nil, 1, 20)
	if err != nil {
		t.Fatalf("list/search returned %v", err)
	}
	if len(list) != 1 || list[0].Resource != ghost {
		t.Fatalf("list/search = %#v, want the ghost resource string unchanged", list)
	}

	if err := w.knowledgeLogic("author").Update(w.space, "k-ghost", types.UpdateKnowledgeArgs{Title: "renamed ghost"}); err != nil {
		t.Fatalf("title-only update was rejected because the stored resource is a ghost: %v", err)
	}
	after := w.knowledge.mustGet(w.space, "k-ghost")
	if after.Resource != ghost || after.Title != "renamed ghost" || w.plaintext(after.Content) != "ghost body" {
		t.Fatalf("title-only update changed the ghost binding or body: %+v", after)
	}
}

func TestKnowledgeLogic_ExplicitGhostWriteRejected(t *testing.T) {
	w := newResourceWorld(t)
	const ghost = "ghost-res"
	w.seedKnowledge("k-ghost", "author", ghost, "ghost body", 0)
	err := w.knowledgeLogic("author").Update(w.space, "k-ghost", types.UpdateKnowledgeArgs{Resource: ghost})
	if err == nil {
		t.Fatal("explicit write of a ghost resource id was accepted; only an omitted resource field may leave a ghost in place")
	}
	if !resourceClientError(err) {
		t.Fatalf("explicit ghost write error = %v, want a clear not-found/invalid resource error", err)
	}
	got := w.knowledge.mustGet(w.space, "k-ghost")
	if got.Resource != ghost || w.plaintext(got.Content) != "ghost body" {
		t.Fatal("rejected explicit ghost write changed the row")
	}
}

func TestKnowledgeLogic_RebindAllowed(t *testing.T) {
	w := newResourceWorld(t)
	w.resources.put(types.Resource{ID: "notes", SpaceID: w.space, Title: "Notes", Tag: "resources"})
	w.resources.put(types.Resource{ID: "diary", SpaceID: w.space, Title: "Diary", Tag: "resources"})
	w.seedKnowledge("k1", "author", "notes", "body", 0)

	if err := w.knowledgeLogic("author").Update(w.space, "k1", types.UpdateKnowledgeArgs{Resource: "diary"}); err != nil {
		t.Fatalf("rebind to an existing resource returned %v", err)
	}
	if got := w.knowledge.mustGet(w.space, "k1"); got.Resource != "diary" || w.plaintext(got.Content) != "body" {
		t.Fatalf("rebind stored %+v", got)
	}
	if err := w.knowledgeLogic("author").Update(w.space, "k1", types.UpdateKnowledgeArgs{Resource: types.DEFAULT_RESOURCE}); err != nil {
		t.Fatalf("rebind back to the default category returned %v", err)
	}
	if got := w.knowledge.mustGet(w.space, "k1"); got.Resource != types.DEFAULT_RESOURCE {
		t.Fatalf("resource = %q, want %s", got.Resource, types.DEFAULT_RESOURCE)
	}
}

func TestResourceCreate_RejectsReservedKnowledgeWord(t *testing.T) {
	w := newResourceWorld(t)
	err := w.resourceLogic("author").CreateResource(w.space, "author", "knowledge", "Notes", "", "resources", 0)
	if err == nil {
		t.Fatal("create accepted reserved id knowledge")
	}
	if _, ok := w.resources.get(w.space, "knowledge"); ok {
		t.Fatal("reserved id knowledge was stored")
	}
	err = w.resourceLogic("author").CreateResource(w.space, "author", "proj", "knowledge", "", "resources", 3)
	if err == nil {
		t.Fatal("create accepted reserved title knowledge")
	}
}

func TestResourceCreate_RejectsMemoryID(t *testing.T) {
	w := newResourceWorld(t)
	err := w.resourceLogic("author").CreateResource(w.space, "author", types.MEMORY_BACKING_RESOURCE, "Mem", "", "resources", 0)
	if err == nil {
		t.Fatal("create accepted reserved id __memory__")
	}
	if _, ok := w.resources.get(w.space, types.MEMORY_BACKING_RESOURCE); ok {
		t.Fatal("reserved id __memory__ was stored")
	}
	if leaksBackingStore(err.Error()) || !resourceClientError(err) {
		t.Fatalf("error = %v, want not allowed/not found without describing the backing store", err)
	}
}

func TestResourceCreate_AllowsCycle(t *testing.T) {
	w := newResourceWorld(t)
	if err := w.resourceLogic("author").CreateResource(w.space, "author", "proj", "Proj", "desc", "resources", 7); err != nil {
		t.Fatalf("create with cycle returned %v; create may set cycle", err)
	}
	got, ok := w.resources.get(w.space, "proj")
	if !ok || got.Cycle != 7 || got.Tag != "resources" || got.Title != "Proj" || got.Description != "desc" {
		t.Fatalf("stored resource = %+v", got)
	}
}

func TestResourceDelete_D2UnbindKeepsBodyVectorsChunksMemories(t *testing.T) {
	// Plan default: unbind sets expired_at to 0 because the default category does not expire.
	w := newResourceWorld(t)
	const body = "keep this body after unbind"
	w.resources.put(types.Resource{ID: "proj", SpaceID: w.space, Title: "Proj", Tag: "resources", Cycle: 7})
	w.seedKnowledge("k-proj", "author", "proj", body, 9_999_999_999)
	w.vectors.tagResource(w.space, "k-proj", "proj")
	w.chunks.put(types.KnowledgeChunk{ID: "c1", KnowledgeID: "k-proj", SpaceID: w.space, Chunk: "chunk-stays"})
	w.memories.put(types.Memory{ID: "mem-1", SpaceID: w.space, KnowledgeID: "k-proj", Title: "registered-memory"})
	w.seedKnowledge("k-other", "author", types.DEFAULT_RESOURCE, "other body", 0)

	err := w.resourceLogic("author").Delete(w.space, "proj")
	if err != nil {
		t.Fatalf("delete returned %v", err)
	}
	got, getErr := w.knowledge.GetKnowledge(context.Background(), w.space, "k-proj")
	if getErr != nil || got == nil {
		t.Fatal("knowledge row was removed; D2 must keep the body and only rebind resource to knowledge")
	}
	if got.Resource != types.DEFAULT_RESOURCE {
		t.Fatalf("resource = %q, want %s", got.Resource, types.DEFAULT_RESOURCE)
	}
	if w.plaintext(got.Content) != body {
		t.Fatal("delete changed the knowledge body")
	}
	if got.ExpiredAt != 0 {
		t.Fatalf("expired_at = %d, plan default for unbind onto the default category is 0", got.ExpiredAt)
	}
	if _, err := w.vectors.GetVector(context.Background(), w.space, "k-proj"); err != nil {
		t.Fatal("vectors were removed; D2 must not delete vectors")
	}
	if !w.chunks.hasKnowledge("k-proj") {
		t.Fatal("chunks were removed; D2 must not delete chunks")
	}
	if !w.memories.has(w.space, "mem-1") {
		t.Fatal("registered memory was removed; D2 must not call deleteRegisteredMemoriesByKnowledgeIDs")
	}
	if _, ok := w.resources.get(w.space, "proj"); ok {
		t.Fatal("resource row still exists")
	}
	other := w.knowledge.mustGet(w.space, "k-other")
	if other.Resource != types.DEFAULT_RESOURCE || w.plaintext(other.Content) != "other body" {
		t.Fatal("delete changed knowledge that was not under the resource")
	}
}

func TestResourceDelete_RejectsDefaultMemoryAndMissing(t *testing.T) {
	t.Run("default", func(t *testing.T) {
		w := newResourceWorld(t)
		w.seedKnowledge("k-default", "author", types.DEFAULT_RESOURCE, "stay", 0)
		err := w.resourceLogic("author").Delete(w.space, types.DEFAULT_RESOURCE)
		if err == nil {
			t.Fatal("delete of the virtual default category succeeded")
		}
		if !resourceClientError(err) {
			t.Fatalf("error = %v, want a clear not-found/not-allowed error", err)
		}
		got, getErr := w.knowledge.GetKnowledge(context.Background(), w.space, "k-default")
		if getErr != nil || got == nil {
			t.Fatal("refused default-category delete removed its knowledge")
		}
		if got.Resource != types.DEFAULT_RESOURCE || w.plaintext(got.Content) != "stay" {
			t.Fatal("refused default-category delete changed its knowledge")
		}
	})

	t.Run("memory", func(t *testing.T) {
		w := newResourceWorld(t)
		w.seedKnowledge("k-mem", "author", types.MEMORY_BACKING_RESOURCE, "SECRET_MEMORY_BACKING", 0)
		err := w.resourceLogic("author").Delete(w.space, types.MEMORY_BACKING_RESOURCE)
		if err == nil {
			t.Fatal("delete of __memory__ succeeded")
		}
		if leaksBackingStore(err.Error()) || strings.Contains(err.Error(), "SECRET_MEMORY_BACKING") {
			t.Fatalf("error leaked the backing store or body: %v", err)
		}
		got, getErr := w.knowledge.GetKnowledge(context.Background(), w.space, "k-mem")
		if getErr != nil || got == nil {
			t.Fatal("refused __memory__ delete removed the backing knowledge")
		}
		if w.plaintext(got.Content) != "SECRET_MEMORY_BACKING" {
			t.Fatal("refused __memory__ delete changed the backing knowledge")
		}
	})

	t.Run("missing", func(t *testing.T) {
		w := newResourceWorld(t)
		err := w.resourceLogic("author").Delete(w.space, "missing-res")
		if err == nil {
			t.Fatal("delete of a missing resource succeeded; want not found")
		}
		if !resourceClientError(err) {
			t.Fatalf("missing resource error = %v, want not found", err)
		}
	})
}

func resourceClientError(err error) bool {
	if err == nil {
		return false
	}
	ce, ok := err.(*errors.CustomizedError)
	if !ok || ce.GetCode() >= 500 {
		return false
	}
	msg := strings.ToLower(err.Error() + " " + ce.Message())
	if strings.Contains(msg, "error.internal") || strings.Contains(msg, "sql:") || strings.Contains(msg, "internal system") {
		return false
	}
	for _, hint := range []string{"not found", "notfound", "does not exist", "不存在", "not allowed", "forbidden", "invalid", "denied", "exist", "resource"} {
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

type resourceWorld struct {
	t         *testing.T
	core      *core.Core
	space     string
	knowledge *memKnowledge
	vectors   *memVectors
	resources *honestResources
	chunks    *logicChunks
	memories  *logicMemories
}

func newResourceWorld(t *testing.T) *resourceWorld {
	t.Helper()
	knowledge := newMemKnowledge()
	vectors := newMemVectors()
	resources := newHonestResources()
	chunks := newLogicChunks()
	memories := newLogicMemories()
	c := &core.Core{}
	c.Plugins = &contractPlugin{appid: "test-app", key: updateContractEncryptKey}
	provider := &sqlstore.Provider{}
	installLogicTx(provider)
	setUnexported(provider, "stores", &sqlstore.Stores{
		KnowledgeStore:      knowledge,
		VectorStore:         vectors,
		ResourceStore:       resources,
		KnowledgeChunkStore: chunks,
		MemoryStore:         memories,
		MemoryBindingStore:  logicBindings{},
		MemoryEdgeStore:     logicEdges{},
	})
	setUnexported(c, "stores", func() *sqlstore.Provider { return provider })
	setUnexported(c, "srv", srv.SetupSrvs())
	return &resourceWorld{
		t: t, core: c, space: "space-resource-contract",
		knowledge: knowledge, vectors: vectors, resources: resources,
		chunks: chunks, memories: memories,
	}
}

func (w *resourceWorld) ctx(userID string) context.Context {
	return context.WithValue(context.Background(), v1.TOKEN_CONTEXT_KEY, security.TokenClaims{
		User: userID, Appid: "test-app",
	})
}

func (w *resourceWorld) knowledgeLogic(userID string) *v1.KnowledgeLogic {
	return v1.NewKnowledgeLogic(w.ctx(userID), w.core)
}

func (w *resourceWorld) resourceLogic(userID string) *v1.ResourceLogic {
	return v1.NewResourceLogic(w.ctx(userID), w.core)
}

func (w *resourceWorld) seedKnowledge(id, userID, resource, plain string, expiredAt int64) {
	w.t.Helper()
	enc, err := w.core.EncryptData([]byte(plain))
	if err != nil {
		w.t.Fatalf("seed encrypt: %v", err)
	}
	w.knowledge.put(types.Knowledge{
		ID: id, SpaceID: w.space, UserID: userID, Title: "title-" + id,
		Resource: resource, Content: types.KnowledgeContent(enc),
		ContentType: types.KNOWLEDGE_CONTENT_TYPE_MARKDOWN,
		Stage:       types.KNOWLEDGE_STAGE_DONE,
		ExpiredAt:   expiredAt,
	})
	if resource != types.MEMORY_BACKING_RESOURCE {
		w.vectors.seed(w.space, id, userID)
		w.vectors.tagResource(w.space, id, resource)
	}
}

func (w *resourceWorld) plaintext(content types.KnowledgeContent) string {
	w.t.Helper()
	plain, err := w.core.DecryptData([]byte(content))
	if err != nil {
		w.t.Fatalf("decrypt: %v", err)
	}
	return string(plain)
}

func (s *memKnowledge) countResource(spaceID, resource string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, row := range s.rows {
		if row.SpaceID == spaceID && row.Resource == resource {
			n++
		}
	}
	return n
}

type honestResources struct {
	mu   sync.Mutex
	rows map[string]*types.Resource
}

func newHonestResources() *honestResources {
	return &honestResources{rows: map[string]*types.Resource{}}
}

func (s *honestResources) put(row types.Resource) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := row
	s.rows[row.SpaceID+"\x00"+row.ID] = &cp
}

func (s *honestResources) get(spaceID, id string) (types.Resource, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.rows[spaceID+"\x00"+id]
	if row == nil {
		return types.Resource{}, false
	}
	return *row, true
}

func (s *honestResources) GetTable(...interface{}) string { return "resource" }
func (s *honestResources) Create(_ context.Context, data types.Resource) error {
	s.put(data)
	return nil
}
func (s *honestResources) GetResource(_ context.Context, spaceID, id string) (*types.Resource, error) {
	row, ok := s.get(spaceID, id)
	if !ok {
		return nil, sql.ErrNoRows
	}
	return &row, nil
}
func (s *honestResources) Update(_ context.Context, spaceID, id, title, desc, tag string, cycle int) error {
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
func (s *honestResources) Delete(_ context.Context, spaceID, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.rows, spaceID+"\x00"+id)
	return nil
}
func (s *honestResources) DeleteAll(_ context.Context, spaceID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, row := range s.rows {
		if row.SpaceID == spaceID {
			delete(s.rows, key)
		}
	}
	return nil
}
func (s *honestResources) ListResources(_ context.Context, spaceID string, _, _ uint64) ([]types.Resource, error) {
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
func (s *honestResources) ListUserResources(context.Context, string, uint64, uint64) ([]types.Resource, error) {
	return nil, nil
}

type logicChunks struct {
	mu   sync.Mutex
	rows map[string]*types.KnowledgeChunk
}

func newLogicChunks() *logicChunks { return &logicChunks{rows: map[string]*types.KnowledgeChunk{}} }

func (s *logicChunks) put(row types.KnowledgeChunk) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := row
	s.rows[row.ID] = &cp
}
func (s *logicChunks) hasKnowledge(knowledgeID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, row := range s.rows {
		if row.KnowledgeID == knowledgeID {
			return true
		}
	}
	return false
}
func (s *logicChunks) GetTable(...interface{}) string { return "knowledge_chunk" }
func (s *logicChunks) Create(_ context.Context, data types.KnowledgeChunk) error {
	s.put(data)
	return nil
}
func (s *logicChunks) BatchCreate(context.Context, []*types.KnowledgeChunk) error { return nil }
func (s *logicChunks) Get(context.Context, string, string, string) (*types.KnowledgeChunk, error) {
	return nil, sql.ErrNoRows
}
func (s *logicChunks) Update(context.Context, string, string, string, string) error { return nil }
func (s *logicChunks) Delete(context.Context, string, string, string) error         { return nil }
func (s *logicChunks) DeleteAll(context.Context, string) error                      { return nil }
func (s *logicChunks) BatchDelete(context.Context, string, string) error            { return nil }
func (s *logicChunks) BatchDeleteByIDs(_ context.Context, knowledgeIDs []string) error {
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
func (s *logicChunks) List(context.Context, string, string) ([]types.KnowledgeChunk, error) {
	return nil, nil
}

type logicMemories struct {
	mu   sync.Mutex
	rows map[string]*types.Memory
}

func newLogicMemories() *logicMemories {
	return &logicMemories{rows: map[string]*types.Memory{}}
}
func (s *logicMemories) put(row types.Memory) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := row
	s.rows[row.SpaceID+"\x00"+row.ID] = &cp
}
func (s *logicMemories) has(spaceID, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rows[spaceID+"\x00"+id] != nil
}
func (s *logicMemories) GetTable(...interface{}) string { return "memory" }
func (s *logicMemories) Create(_ context.Context, data types.Memory) error {
	s.put(data)
	return nil
}
func (s *logicMemories) Get(context.Context, string, string) (*types.Memory, error) {
	return nil, sql.ErrNoRows
}
func (s *logicMemories) GetByKnowledgeID(context.Context, string, string) (*types.Memory, error) {
	return nil, sql.ErrNoRows
}
func (s *logicMemories) Update(context.Context, string, string, types.UpdateMemoryArgs) error {
	return nil
}
func (s *logicMemories) Delete(_ context.Context, spaceID, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.rows, spaceID+"\x00"+id)
	return nil
}
func (s *logicMemories) DeleteByIDs(_ context.Context, spaceID string, ids []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		delete(s.rows, spaceID+"\x00"+id)
	}
	return nil
}
func (s *logicMemories) DeleteAll(context.Context, string) error { return nil }
func (s *logicMemories) List(_ context.Context, opts types.GetMemoryOptions, _, _ uint64) ([]types.Memory, error) {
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
func (s *logicMemories) Total(ctx context.Context, opts types.GetMemoryOptions) (uint64, error) {
	list, err := s.List(ctx, opts, 0, 0)
	return uint64(len(list)), err
}

type logicBindings struct{}

func (logicBindings) GetTable(...interface{}) string { return "memory_binding" }
func (logicBindings) Create(context.Context, types.MemoryBinding) error {
	return nil
}
func (logicBindings) Update(context.Context, string, string, types.MemoryBinding) error {
	return nil
}
func (logicBindings) Delete(context.Context, string, string) error { return nil }
func (logicBindings) DeleteByMemoryIDs(context.Context, string, []string) error {
	return nil
}
func (logicBindings) DeleteAll(context.Context, string) error { return nil }
func (logicBindings) List(context.Context, types.GetMemoryBindingOptions, uint64, uint64) ([]types.MemoryBinding, error) {
	return nil, nil
}

type logicEdges struct{}

func (logicEdges) GetTable(...interface{}) string                 { return "memory_edge" }
func (logicEdges) Create(context.Context, types.MemoryEdge) error { return nil }
func (logicEdges) Delete(context.Context, string, string) error   { return nil }
func (logicEdges) DeleteByMemoryIDs(context.Context, string, []string) error {
	return nil
}
func (logicEdges) DeleteAll(context.Context, string) error { return nil }
func (logicEdges) List(context.Context, types.GetMemoryEdgeOptions, uint64, uint64) ([]types.MemoryEdge, error) {
	return nil, nil
}

func installLogicTx(provider *sqlstore.Provider) {
	db, err := sql.Open("quka-logic-tx", "")
	if err != nil {
		panic(err)
	}
	sp := &pkgsql.SqlProvider{}
	setUnexported(sp, "master", sqlx.NewDb(db, "quka-logic-tx"))
	setUnexported(provider, "SqlProvider", sp)
}

type logicTxDriver struct{}

func (logicTxDriver) Open(string) (driver.Conn, error) { return logicTxConn{}, nil }

type logicTxConn struct{}

func (logicTxConn) Prepare(string) (driver.Stmt, error) { return logicTxStmt{}, nil }
func (logicTxConn) Close() error                        { return nil }
func (logicTxConn) Begin() (driver.Tx, error)           { return logicTx{}, nil }
func (logicTxConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return logicTx{}, nil
}

type logicTx struct{}

func (logicTx) Commit() error   { return nil }
func (logicTx) Rollback() error { return nil }

type logicTxStmt struct{}

func (logicTxStmt) Close() error  { return nil }
func (logicTxStmt) NumInput() int { return -1 }
func (logicTxStmt) Exec([]driver.Value) (driver.Result, error) {
	return driver.RowsAffected(0), nil
}
func (logicTxStmt) Query([]driver.Value) (driver.Rows, error) { return nil, sql.ErrNoRows }
