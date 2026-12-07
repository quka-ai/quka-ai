package v1_test

import (
	"context"
	"database/sql"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
	"github.com/pgvector/pgvector-go"

	"github.com/quka-ai/quka-ai/app/core"
	"github.com/quka-ai/quka-ai/app/core/srv"
	v1 "github.com/quka-ai/quka-ai/app/logic/v1"
	"github.com/quka-ai/quka-ai/app/store/sqlstore"
	"github.com/quka-ai/quka-ai/pkg/ai"
	"github.com/quka-ai/quka-ai/pkg/errors"
	"github.com/quka-ai/quka-ai/pkg/security"
	"github.com/quka-ai/quka-ai/pkg/types"
	"github.com/quka-ai/quka-ai/pkg/utils"
)

// These tests lock the approved KnowledgeLogic.Update contract.
// Metadata-only updates must keep the stored body and must not restart
// summarization/vectorization. They fail on current code for that reason.
// Do not "fix" them by weakening the assertions or by editing production code
// from the test change.

const updateContractEncryptKey = "0123456789abcdef0123456789abcdef"

func TestKnowledgeUpdate_MetadataOnlyPreservesBodyAndSkipsReprocess(t *testing.T) {
	if len(updateContractEncryptKey) != 32 {
		t.Fatal("fixture encrypt key must be 32 bytes for AES-256")
	}

	const (
		spaceID  = "space-update-contract"
		id       = "knowledge-update-contract"
		author   = "author-update-contract"
		original = "original body must survive a metadata-only update"
	)

	cases := []struct {
		name    string
		encrypt bool
		args    types.UpdateKnowledgeArgs
		check   func(t *testing.T, got *types.Knowledge)
	}{
		{
			name:    "title_only",
			encrypt: false,
			args:    types.UpdateKnowledgeArgs{Title: "renamed title"},
			check: func(t *testing.T, got *types.Knowledge) {
				if got.Title != "renamed title" {
					t.Fatalf("title = %q, want renamed title", got.Title)
				}
			},
		},
		{
			name:    "title_only",
			encrypt: true,
			args:    types.UpdateKnowledgeArgs{Title: "renamed title"},
			check: func(t *testing.T, got *types.Knowledge) {
				if got.Title != "renamed title" {
					t.Fatalf("title = %q, want renamed title", got.Title)
				}
			},
		},
		{
			name:    "tags_only",
			encrypt: false,
			args:    types.UpdateKnowledgeArgs{Tags: []string{"alpha", "beta"}},
			check: func(t *testing.T, got *types.Knowledge) {
				if !reflect.DeepEqual([]string(got.Tags), []string{"alpha", "beta"}) {
					t.Fatalf("tags = %#v, want [alpha beta]", got.Tags)
				}
			},
		},
		{
			name:    "tags_only",
			encrypt: true,
			args:    types.UpdateKnowledgeArgs{Tags: []string{"alpha", "beta"}},
			check: func(t *testing.T, got *types.Knowledge) {
				if !reflect.DeepEqual([]string(got.Tags), []string{"alpha", "beta"}) {
					t.Fatalf("tags = %#v, want [alpha beta]", got.Tags)
				}
			},
		},
		{
			name:    "resource_only",
			encrypt: false,
			args:    types.UpdateKnowledgeArgs{Resource: "notes"},
			check: func(t *testing.T, got *types.Knowledge) {
				if got.Resource != "notes" {
					t.Fatalf("resource = %q, want notes", got.Resource)
				}
			},
		},
		{
			name:    "resource_only",
			encrypt: true,
			args:    types.UpdateKnowledgeArgs{Resource: "notes"},
			check: func(t *testing.T, got *types.Knowledge) {
				if got.Resource != "notes" {
					t.Fatalf("resource = %q, want notes", got.Resource)
				}
			},
		},
		{
			name:    "explicit_empty_content_with_title",
			encrypt: true,
			args: types.UpdateKnowledgeArgs{
				Title:   "renamed title",
				Content: types.KnowledgeContent(""),
			},
			check: func(t *testing.T, got *types.Knowledge) {
				if got.Title != "renamed title" {
					t.Fatalf("title = %q, want renamed title", got.Title)
				}
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name+"/encrypt_"+boolName(tc.encrypt), func(t *testing.T) {
			w := newUpdateContractWorld(t, tc.encrypt)
			w.seedKnowledge(types.Knowledge{
				ID:       id,
				SpaceID:  spaceID,
				UserID:   author,
				Title:    "old title",
				Resource: types.DEFAULT_RESOURCE,
				Tags:     pq.StringArray{"keep"},
				Stage:    types.KNOWLEDGE_STAGE_DONE,
			}, original)
			beforeVec := w.vectors.snapshot(spaceID, id)

			err := w.logic(author).Update(spaceID, id, tc.args)
			if err != nil {
				t.Fatalf("Update returned error: %v", err)
			}

			got := w.knowledge.mustGet(spaceID, id)
			plain := w.plaintext(got.Content)
			if plain != original {
				t.Fatalf("metadata-only update replaced the stored body (encrypt=%v, last content write %d bytes, stage written %s): plaintext = %q, want %q",
					tc.encrypt, len(w.knowledge.lastUpdate.Content), w.knowledge.lastUpdate.Stage, plain, original)
			}
			if got.Stage != types.KNOWLEDGE_STAGE_DONE {
				t.Fatalf("metadata-only update moved stage from Done to %s; omitting content must not re-run summarization or vectorization", got.Stage)
			}
			if w.vectors.writes != 0 {
				t.Fatalf("metadata-only update wrote vectors %d times; vectors must stay unchanged", w.vectors.writes)
			}
			afterVec := w.vectors.snapshot(spaceID, id)
			if afterVec != beforeVec {
				t.Fatalf("vector row changed on metadata-only update: before %#v after %#v", beforeVec, afterVec)
			}
			if got.UserID != author {
				t.Fatalf("user_id changed from %s to %s", author, got.UserID)
			}
			tc.check(t, got)
		})
	}
}

func TestKnowledgeUpdate_ContentChangeRewritesBodyAndMarksReprocess(t *testing.T) {
	const (
		spaceID  = "space-update-contract"
		id       = "knowledge-update-contract"
		author   = "author-update-contract"
		original = "original body"
		updated  = "replacement markdown body"
	)

	for _, encrypt := range []bool{false, true} {
		encrypt := encrypt
		t.Run("encrypt_"+boolName(encrypt), func(t *testing.T) {
			w := newUpdateContractWorld(t, encrypt)
			w.seedKnowledge(types.Knowledge{
				ID:       id,
				SpaceID:  spaceID,
				UserID:   author,
				Title:    "old title",
				Resource: types.DEFAULT_RESOURCE,
				Stage:    types.KNOWLEDGE_STAGE_DONE,
			}, original)

			err := w.logic(author).Update(spaceID, id, types.UpdateKnowledgeArgs{
				Content:     types.KnowledgeContent(updated),
				ContentType: types.KNOWLEDGE_CONTENT_TYPE_MARKDOWN,
			})
			if err != nil {
				t.Fatalf("Update returned error: %v", err)
			}

			got := w.knowledge.mustGet(spaceID, id)
			plain := w.plaintext(got.Content)
			if plain != updated {
				t.Fatalf("content change plaintext = %q, want full replacement %q", plain, updated)
			}
			if plain == original || (original != "" && len(plain) < len(updated)) {
				t.Fatalf("content change did not fully replace the field")
			}
			if got.Stage != types.KNOWLEDGE_STAGE_SUMMARIZE {
				t.Fatalf("content change left stage at %s, want Summarize so the existing reprocess path still runs", got.Stage)
			}
			if encrypt && string(got.Content) == updated {
				t.Fatalf("encryption on stored the new body as plaintext")
			}
			if got.UserID != author {
				t.Fatalf("user_id changed from %s to %s", author, got.UserID)
			}
		})
	}
}

func TestKnowledgeUpdate_MemoryBackingIsNotFoundAndUnchanged(t *testing.T) {
	const (
		spaceID = "space-update-contract"
		id      = "memory-backing-knowledge"
		secret  = "SECRET_MEMORY_BACKING_DO_NOT_LEAK"
	)
	w := newUpdateContractWorld(t, true)
	w.seedKnowledge(types.Knowledge{
		ID:       id,
		SpaceID:  spaceID,
		UserID:   "author-update-contract",
		Title:    "hidden",
		Resource: types.MEMORY_BACKING_RESOURCE,
		Stage:    types.KNOWLEDGE_STAGE_DONE,
	}, secret)

	err := w.logic("author-update-contract").Update(spaceID, id, types.UpdateKnowledgeArgs{Title: "renamed"})
	if err == nil {
		t.Fatal("updating __memory__ backing knowledge succeeded")
	}
	if !updateNotFound(err) {
		t.Fatalf("updating __memory__ backing knowledge: got %v, want not found without revealing the backing store", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("not-found error leaked backing content")
	}
	got := w.knowledge.mustGet(spaceID, id)
	if w.plaintext(got.Content) != secret || got.Title != "hidden" {
		t.Fatal("__memory__ backing knowledge was modified")
	}
}

func TestKnowledgeUpdate_WrongSpaceIsNotFoundAndUnchanged(t *testing.T) {
	const (
		spaceID = "space-update-contract"
		other   = "space-other"
		id      = "knowledge-update-contract"
		secret  = "body stays in the original space"
	)
	w := newUpdateContractWorld(t, false)
	w.seedKnowledge(types.Knowledge{
		ID:       id,
		SpaceID:  spaceID,
		UserID:   "author-update-contract",
		Title:    "old title",
		Resource: types.DEFAULT_RESOURCE,
		Stage:    types.KNOWLEDGE_STAGE_DONE,
	}, secret)

	err := w.logic("author-update-contract").Update(other, id, types.UpdateKnowledgeArgs{Title: "stolen"})
	if err == nil {
		t.Fatal("update in another space succeeded")
	}
	if !updateNotFound(err) {
		t.Fatalf("wrong-space update: got %v, want not found", err)
	}
	got := w.knowledge.mustGet(spaceID, id)
	if w.plaintext(got.Content) != secret || got.Title != "old title" {
		t.Fatal("wrong-space update modified the knowledge in its real space")
	}
}

func TestKnowledgeUpdate_DoesNotReassignUserID(t *testing.T) {
	const (
		spaceID = "space-update-contract"
		id      = "knowledge-update-contract"
		author  = "author-update-contract"
	)
	w := newUpdateContractWorld(t, false)
	w.seedKnowledge(types.Knowledge{
		ID:       id,
		SpaceID:  spaceID,
		UserID:   author,
		Title:    "old title",
		Resource: types.DEFAULT_RESOURCE,
		Stage:    types.KNOWLEDGE_STAGE_DONE,
	}, "body")

	// UpdateKnowledgeArgs has no owner field. A metadata update must leave attribution alone.
	if err := w.logic("someone-else").Update(spaceID, id, types.UpdateKnowledgeArgs{Title: "renamed"}); err != nil {
		t.Fatalf("Update returned error: %v", err)
	}
	got := w.knowledge.mustGet(spaceID, id)
	if got.UserID != author {
		t.Fatalf("user_id = %s, want %s", got.UserID, author)
	}
}

func boolName(v bool) string {
	if v {
		return "on"
	}
	return "off"
}

func updateNotFound(err error) bool {
	ce, ok := err.(*errors.CustomizedError)
	if !ok || ce == nil {
		return false
	}
	return ce.GetCode() == 404
}

type updateContractWorld struct {
	t         *testing.T
	core      *core.Core
	knowledge *memKnowledge
	vectors   *memVectors
}

func newUpdateContractWorld(t *testing.T, encrypt bool) *updateContractWorld {
	t.Helper()
	key := ""
	if encrypt {
		key = updateContractEncryptKey
	}
	knowledge := newMemKnowledge()
	vectors := newMemVectors()
	c := &core.Core{}
	c.Plugins = &contractPlugin{appid: "test-app", key: key}
	provider := &sqlstore.Provider{}
	setUnexported(provider, "stores", &sqlstore.Stores{
		KnowledgeStore: knowledge,
		VectorStore:    vectors,
		// notes is a real row so the metadata-only rebind stays legal
		// once a non-default resource must exist in the table.
		ResourceStore: contractResources{},
	})
	setUnexported(c, "stores", func() *sqlstore.Provider { return provider })
	setUnexported(c, "srv", srv.SetupSrvs())
	return &updateContractWorld{t: t, core: c, knowledge: knowledge, vectors: vectors}
}

func (w *updateContractWorld) logic(userID string) *v1.KnowledgeLogic {
	ctx := context.WithValue(context.Background(), v1.TOKEN_CONTEXT_KEY, security.TokenClaims{
		User:  userID,
		Appid: "test-app",
	})
	return v1.NewKnowledgeLogic(ctx, w.core)
}

func (w *updateContractWorld) seedKnowledge(k types.Knowledge, plain string) {
	w.t.Helper()
	enc, err := w.core.EncryptData([]byte(plain))
	if err != nil {
		w.t.Fatalf("seed encrypt: %v", err)
	}
	k.Content = types.KnowledgeContent(enc)
	if k.ContentType == "" {
		k.ContentType = types.KNOWLEDGE_CONTENT_TYPE_MARKDOWN
	}
	w.knowledge.put(k)
	w.vectors.seed(k.SpaceID, k.ID, k.UserID)
}

func (w *updateContractWorld) plaintext(content types.KnowledgeContent) string {
	w.t.Helper()
	plain, err := w.core.DecryptData([]byte(content))
	if err != nil {
		w.t.Fatalf("decrypt stored content (%d bytes): %v", len(content), err)
	}
	return string(plain)
}

func setUnexported(target any, name string, value any) {
	rv := reflect.ValueOf(target)
	if rv.Kind() != reflect.Pointer || rv.IsNil() {
		panic("setUnexported target must be a non-nil pointer")
	}
	elem := rv.Elem()
	sf, ok := elem.Type().FieldByName(name)
	if !ok {
		panic("missing field " + name)
	}
	field := reflect.NewAt(sf.Type, unsafe.Add(unsafe.Pointer(elem.UnsafeAddr()), sf.Offset)).Elem()
	field.Set(reflect.ValueOf(value))
}

type contractPlugin struct {
	appid string
	key   string
}

func (p *contractPlugin) Name() string             { return "contract" }
func (p *contractPlugin) Install(*core.Core) error { return nil }
func (p *contractPlugin) DefaultAppid() string     { return p.appid }
func (p *contractPlugin) TryLock(context.Context, string) (bool, error) {
	return true, nil
}
func (p *contractPlugin) UseLimiter(*gin.Context, string, string, ...core.LimitOption) core.Limiter {
	return nil
}
func (p *contractPlugin) FileStorage() core.FileStorage { return nil }
func (p *contractPlugin) CreateUserDefaultPlan(context.Context, string, string) (string, error) {
	return "pro", nil
}
func (p *contractPlugin) AIChatLogic(string) core.AIChatLogic { return nil }
func (p *contractPlugin) GetChatSessionSeqID(context.Context, string, string) (int64, error) {
	return 1, nil
}
func (p *contractPlugin) GenMessageID() string { return "msg-contract" }
func (p *contractPlugin) EncryptData(data []byte) ([]byte, error) {
	if p.key == "" {
		return append([]byte(nil), data...), nil
	}
	return utils.EncryptCFB(data, []byte(p.key))
}
func (p *contractPlugin) DecryptData(data []byte) ([]byte, error) {
	if p.key == "" {
		return append([]byte(nil), data...), nil
	}
	if len(data) == 0 {
		return []byte{}, nil
	}
	return utils.DecryptCFB(data, []byte(p.key))
}
func (p *contractPlugin) DeleteSpace(context.Context, string) error { return nil }
func (p *contractPlugin) Rerank(string, []*types.Knowledge) ([]*types.Knowledge, *ai.Usage, error) {
	return nil, nil, nil
}
func (p *contractPlugin) AppendKnowledgeContentToDocs(docs []*types.PassageInfo, _ []*types.Knowledge) ([]*types.PassageInfo, error) {
	return docs, nil
}

type memKnowledge struct {
	mu         sync.Mutex
	rows       map[string]*types.Knowledge
	lastUpdate types.UpdateKnowledgeArgs
}

func newMemKnowledge() *memKnowledge {
	return &memKnowledge{rows: map[string]*types.Knowledge{}}
}

func knowledgeKey(spaceID, id string) string { return spaceID + "\x00" + id }

func (s *memKnowledge) put(k types.Knowledge) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := cloneKnowledge(k)
	s.rows[knowledgeKey(k.SpaceID, k.ID)] = &cp
}

func (s *memKnowledge) mustGet(spaceID, id string) *types.Knowledge {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.rows[knowledgeKey(spaceID, id)]
	if row == nil {
		panic("missing knowledge " + spaceID + "/" + id)
	}
	cp := cloneKnowledge(*row)
	return &cp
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
	row := s.rows[knowledgeKey(spaceID, id)]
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
	row := s.rows[knowledgeKey(spaceID, id)]
	if row == nil {
		return sql.ErrNoRows
	}
	// Match sqlstore.KnowledgeStore.Update: empty content is not written,
	// non-empty content (including ciphertext of empty plaintext) is.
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
	for _, row := range s.rows {
		if row.ID == knowledgeID {
			row.ExpiredAt = expiredAt
		}
	}
	return nil
}

func knowledgeMatches(row *types.Knowledge, opts types.GetKnowledgeOptions) bool {
	if opts.SpaceID != "" && row.SpaceID != opts.SpaceID {
		return false
	}
	if opts.ID != "" && row.ID != opts.ID {
		return false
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
	if !opts.IncludeExpired && !opts.ExpiredOnly && row.ExpiredAt != 0 && row.ExpiredAt <= time.Now().Unix() {
		return false
	}
	return true
}

// contractResources makes the id "notes" a real row for the existing
// metadata-only rebind test. Every other id, including the virtual default
// and __memory__, is absent.
type contractResources struct{}

func (contractResources) GetTable(...interface{}) string { return "resource" }
func (contractResources) Create(context.Context, types.Resource) error {
	return nil
}
func (contractResources) GetResource(_ context.Context, spaceID, id string) (*types.Resource, error) {
	if id == "notes" {
		return &types.Resource{ID: "notes", SpaceID: spaceID, Title: "notes", Tag: "resources"}, nil
	}
	return nil, sql.ErrNoRows
}
func (contractResources) Update(context.Context, string, string, string, string, string, int) error {
	return nil
}
func (contractResources) Delete(context.Context, string, string) error { return nil }
func (contractResources) DeleteAll(context.Context, string) error      { return nil }
func (contractResources) ListResources(_ context.Context, spaceID string, _, _ uint64) ([]types.Resource, error) {
	return []types.Resource{{ID: "notes", SpaceID: spaceID, Title: "notes", Tag: "resources"}}, nil
}
func (contractResources) ListUserResources(context.Context, string, uint64, uint64) ([]types.Resource, error) {
	return nil, nil
}

type memVectors struct {
	mu     sync.Mutex
	rows   map[string]vectorSnap
	writes int
}

type vectorSnap struct {
	id       string
	userID   string
	emb      string
	resource string
}

func newMemVectors() *memVectors {
	return &memVectors{rows: map[string]vectorSnap{}}
}

func (s *memVectors) seed(spaceID, knowledgeID, userID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows[knowledgeKey(spaceID, knowledgeID)] = vectorSnap{id: knowledgeID + "-vec", userID: userID, emb: "1,2,3"}
}

func (s *memVectors) tagResource(spaceID, knowledgeID, resource string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.rows[knowledgeKey(spaceID, knowledgeID)]
	row.resource = resource
	s.rows[knowledgeKey(spaceID, knowledgeID)] = row
}

func (s *memVectors) snapshot(spaceID, knowledgeID string) vectorSnap {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rows[knowledgeKey(spaceID, knowledgeID)]
}

func (s *memVectors) write(spaceID, knowledgeID string) {
	s.writes++
	row := s.rows[knowledgeKey(spaceID, knowledgeID)]
	row.emb = "mutated"
	s.rows[knowledgeKey(spaceID, knowledgeID)] = row
}

func (s *memVectors) GetTable(...interface{}) string { return "vector" }

func (s *memVectors) Create(_ context.Context, data types.Vector) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.write(data.SpaceID, data.KnowledgeID)
	return nil
}

func (s *memVectors) BatchCreate(_ context.Context, datas []types.Vector) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, data := range datas {
		s.write(data.SpaceID, data.KnowledgeID)
	}
	return nil
}

func (s *memVectors) GetVector(_ context.Context, spaceID, knowledgeID string) (*types.Vector, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.rows[knowledgeKey(spaceID, knowledgeID)]
	if !ok {
		return nil, sql.ErrNoRows
	}
	return &types.Vector{ID: row.id, SpaceID: spaceID, KnowledgeID: knowledgeID, UserID: row.userID, Embedding: pgvector.NewVector([]float32{1, 2, 3})}, nil
}

func (s *memVectors) Update(_ context.Context, spaceID, knowledgeID, id string, _ pgvector.Vector) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.write(spaceID, knowledgeID)
	row := s.rows[knowledgeKey(spaceID, knowledgeID)]
	row.id = id
	s.rows[knowledgeKey(spaceID, knowledgeID)] = row
	return nil
}

func (s *memVectors) Delete(_ context.Context, spaceID, knowledgeID, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writes++
	delete(s.rows, knowledgeKey(spaceID, knowledgeID))
	return nil
}

func (s *memVectors) BatchDelete(_ context.Context, spaceID string, knowledgeIDs []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writes++
	for _, id := range knowledgeIDs {
		delete(s.rows, knowledgeKey(spaceID, id))
	}
	return nil
}

func (s *memVectors) DeleteAll(context.Context, string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writes++
	s.rows = map[string]vectorSnap{}
	return nil
}

func (s *memVectors) DeleteByResource(_ context.Context, spaceID, resource string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writes++
	prefix := spaceID + "\x00"
	for key, row := range s.rows {
		if strings.HasPrefix(key, prefix) && row.resource == resource {
			delete(s.rows, key)
		}
	}
	return nil
}

func (s *memVectors) ListVectors(context.Context, types.GetVectorsOptions, uint64, uint64) ([]types.Vector, error) {
	panic("test double: VectorStore.ListVectors")
}

func (s *memVectors) Query(context.Context, types.GetVectorsOptions, pgvector.Vector, uint64) ([]types.QueryResult, error) {
	panic("test double: VectorStore.Query")
}
