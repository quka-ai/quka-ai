package v1

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/pgvector/pgvector-go"
	"github.com/samber/lo"
	"github.com/sashabaranov/go-openai"

	"github.com/quka-ai/quka-ai/app/core"
	"github.com/quka-ai/quka-ai/app/core/srv"
	"github.com/quka-ai/quka-ai/app/logic/v1/process"
	"github.com/quka-ai/quka-ai/pkg/ai"
	"github.com/quka-ai/quka-ai/pkg/errors"
	"github.com/quka-ai/quka-ai/pkg/i18n"
	"github.com/quka-ai/quka-ai/pkg/safe"
	"github.com/quka-ai/quka-ai/pkg/types"
	"github.com/quka-ai/quka-ai/pkg/utils"
	"github.com/quka-ai/quka-ai/pkg/utils/editorjs"
)

type KnowledgeLogic struct {
	UserInfo
	ctx  context.Context
	core *core.Core
}

func NewKnowledgeLogic(ctx context.Context, core *core.Core) *KnowledgeLogic {
	l := &KnowledgeLogic{
		ctx:      ctx,
		core:     core,
		UserInfo: SetupUserInfo(ctx, core),
	}

	return l
}

func (l *KnowledgeLogic) GetKnowledge(spaceID, id string) (*types.Knowledge, error) {
	data, err := l.core.Store().KnowledgeStore().GetKnowledge(l.ctx, spaceID, id)
	if err != nil && err != sql.ErrNoRows {
		return nil, errors.New("KnowledgeLogic.GetKnowledge.KnowledgeStore.GetKnowledge", i18n.ERROR_INTERNAL, err)
	}

	if data == nil {
		return nil, errors.New("KnowledgeLogic.GetKnowledge.KnowledgeStore.GetKnowledge.nil", i18n.ERROR_NOT_FOUND, err).Code(http.StatusNotFound)
	}
	if isMemoryBackingKnowledge(data) {
		return nil, errors.New("KnowledgeLogic.GetKnowledge.MemoryBackingKnowledge", i18n.ERROR_NOT_FOUND, nil).Code(http.StatusNotFound)
	}

	if len(data.Content) > 0 {
		if data.Content, err = l.core.DecryptData(data.Content); err != nil {
			return nil, errors.New("KnowledgeLogic.GetJournal.DecryptData", i18n.ERROR_INTERNAL, err)
		}

		// 替换静态资源URL为预签名URL
		switch data.ContentType {
		case types.KNOWLEDGE_CONTENT_TYPE_BLOCKS:
			data.Content = editorjs.ReplaceEditorJSBlocksJsonStaticResourcesWithPresignedURL(
				data.Content,
				l.core.Plugins.FileStorage(),
			)
		case types.KNOWLEDGE_CONTENT_TYPE_BLOCKS_V2:
			data.Content = editorjs.ReplaceBlockNoteBlocksJsonStaticResourcesWithPresignedURL(
				data.Content,
				l.core.Plugins.FileStorage(),
			)
		default:
			data.Content = types.KnowledgeContent(editorjs.ReplaceMarkdownStaticResourcesWithPresignedURL(
				data.Content.String(),
				l.core.Plugins.FileStorage(),
			))
		}
		data.Content = types.KnowledgeContent(data.Content)
	}

	return data, nil
}

func (l *KnowledgeLogic) GetTimeRangeLiteKnowledges(spaceID string, st, et time.Time) ([]*types.KnowledgeLite, error) {
	if et.Sub(st).Hours() > 48 {
		return nil, errors.New("KnowledgeLogic.GetTimeRangeLiteKnowledges.InvalidTimeRange", i18n.ERROR_INVALIDARGUMENT, nil).Code(http.StatusBadRequest)
	}
	data, err := l.core.Store().KnowledgeStore().ListLiteKnowledges(l.ctx, types.GetKnowledgeOptions{
		SpaceID: spaceID,
		UserID:  l.GetUserInfo().User,
		TimeRange: &struct {
			St int64
			Et int64
		}{
			St: st.Unix(),
			Et: et.Unix(),
		},
	}, types.NO_PAGINATION, types.NO_PAGINATION)
	if err != nil && err != sql.ErrNoRows {
		return nil, errors.New("KnowledgeLogic.GetTimeRangeLiteKnowledges.KnowledgeStore.ListLiteKnowledges", i18n.ERROR_INTERNAL, err)
	}

	return data, nil
}

func (l *KnowledgeLogic) ListKnowledges(opts types.GetKnowledgeOptions, page, pagesize uint64) ([]*types.Knowledge, uint64, error) {
	list, err := l.core.Store().KnowledgeStore().ListKnowledges(l.ctx, opts, page, pagesize)
	if err != nil && err != sql.ErrNoRows {
		return nil, 0, errors.New("KnowledgeLogic.ListKnowledge.KnowledgeStore.ListKnowledge", i18n.ERROR_INTERNAL, err)
	}

	for _, v := range list {
		if v.Content, err = l.core.DecryptData(v.Content); err != nil {
			return nil, 0, errors.New("KnowledgeLogic.ListKnowledges.DecryptData", i18n.ERROR_INTERNAL, err)
		}
	}

	total, err := l.core.Store().KnowledgeStore().Total(l.ctx, opts)
	if err != nil {
		return nil, 0, errors.New("KnowledgeLogic.ListKnowledge.KnowledgeStore.Total", i18n.ERROR_INTERNAL, err)
	}

	return list, total, nil
}

// ListUserKnowledges 获取用户创建的知识（排除 chunk 类型）
func (l *KnowledgeLogic) ListUserKnowledges(spaceID string, keywords string, resource *types.ResourceQuery, page, pagesize uint64) ([]*types.Knowledge, uint64, error) {
	var empty bool
	resource, empty = filterMemoryBackingResource(resource)
	if empty {
		return nil, 0, nil
	}
	opts := types.GetKnowledgeOptions{
		SpaceID:  spaceID,
		Resource: resource,
		Keywords: keywords,
		// ExcludeKind: []types.KnowledgeKind{types.KNOWLEDGE_KIND_CHUNK},
	}
	return l.ListKnowledges(opts, page, pagesize)
}

func (l *KnowledgeLogic) ListChunkKnowledges(spaceID string, resource *types.ResourceQuery, page, pagesize uint64) ([]*types.Knowledge, uint64, error) {
	opts := types.GetKnowledgeOptions{
		SpaceID:  spaceID,
		Resource: resource,
		Kind:     []types.KnowledgeKind{types.KNOWLEDGE_KIND_CHUNK},
	}
	return l.ListKnowledges(opts, page, pagesize)
}

func isMemoryBackingKnowledge(knowledge *types.Knowledge) bool {
	return knowledge != nil && knowledge.Resource == types.MEMORY_BACKING_RESOURCE
}

func filterMemoryBackingResource(resource *types.ResourceQuery) (*types.ResourceQuery, bool) {
	if resource == nil {
		return &types.ResourceQuery{Exclude: []string{types.MEMORY_BACKING_RESOURCE}}, false
	}

	next := &types.ResourceQuery{
		Include: append([]string(nil), resource.Include...),
		Exclude: append([]string(nil), resource.Exclude...),
	}

	if len(next.Include) > 0 {
		next.Include = lo.Filter(next.Include, func(item string, _ int) bool {
			return item != types.MEMORY_BACKING_RESOURCE
		})
		if len(next.Include) == 0 {
			return nil, true
		}
		return next, false
	}

	if !lo.Contains(next.Exclude, types.MEMORY_BACKING_RESOURCE) {
		next.Exclude = append(next.Exclude, types.MEMORY_BACKING_RESOURCE)
	}
	return next, false
}

func (l *KnowledgeLogic) GetTaskKnowledges(spaceID, taskID string, page, pagesize uint64) ([]*types.Knowledge, uint64, error) {
	// 先获取 task 信息，通过 task 的 Resource 字段来查询对应的 knowledge
	task, err := l.core.Store().ContentTaskStore().GetTask(l.ctx, taskID)
	if err != nil {
		return nil, 0, errors.New("KnowledgeLogic.GetTaskKnowledges.ContentTaskStore.GetTask", i18n.ERROR_INTERNAL, err)
	}

	if task == nil || task.SpaceID != spaceID {
		return nil, 0, errors.New("KnowledgeLogic.GetTaskKnowledges.TaskNotFound", i18n.ERROR_NOT_FOUND, nil)
	}

	opts := types.GetKnowledgeOptions{
		SpaceID:  spaceID,
		Resource: &types.ResourceQuery{Include: []string{task.Resource}},
		Kind:     []types.KnowledgeKind{types.KNOWLEDGE_KIND_CHUNK},
	}
	return l.ListKnowledges(opts, page, pagesize)
}

func (l *KnowledgeLogic) Delete(spaceID, id string) error {
	user := l.GetUserInfo()
	if err := l.core.Srv().RBAC().Check(user, l.lazyRolerFromKnowledgeID(spaceID, id), srv.PermissionEdit); err != nil {
		return errors.Trace("KnowledgeLogic.Delete", err)
	}

	knowledge, err := l.core.Store().KnowledgeStore().GetKnowledge(l.ctx, spaceID, id)
	if err != nil && err != sql.ErrNoRows {
		return errors.New("KnowledgeLogic.KnowledgeStore.GetKnowledge", i18n.ERROR_INTERNAL, err)
	}
	if knowledge == nil {
		return nil
	}
	if isMemoryBackingKnowledge(knowledge) {
		return errors.New("KnowledgeLogic.Delete.MemoryBackingKnowledge", i18n.ERROR_NOT_FOUND, nil).Code(http.StatusNotFound)
	}

	return l.core.Store().Transaction(l.ctx, func(ctx context.Context) error {
		if knowledge.ContentType == types.KNOWLEDGE_CONTENT_TYPE_BLOCKS || knowledge.ContentType == types.KNOWLEDGE_CONTENT_TYPE_BLOCKS_V2 {
			actData, err := l.core.DecryptData(knowledge.Content)
			if err != nil {
				slog.Error("Failed to decrypt knowledge data for mark file status to delete", slog.String("error", err.Error()))
				actData = knowledge.Content
			}
			if err = UpdateFilesToDelete(ctx, l.core, spaceID, actData, knowledge.ContentType); err != nil {
				slog.Error("Failed to remark knowledge files to delete status", slog.String("knowledge_id", id), slog.String("space_id", spaceID), slog.Any("error", err))
			}
		}

		if err := l.core.Store().KnowledgeStore().Delete(ctx, spaceID, id); err != nil {
			return errors.New("KnowledgeLogic.Delete.KnowledgeStore.Delete", i18n.ERROR_INTERNAL, err)
		}

		if err := l.core.Store().KnowledgeChunkStore().BatchDelete(ctx, spaceID, id); err != nil {
			return errors.New("KnowledgeLogic.Delete.KnowledgeChunkStore.BatchDelete", i18n.ERROR_INTERNAL, err)
		}

		if err := l.core.Store().VectorStore().BatchDelete(ctx, spaceID, []string{id}); err != nil {
			return errors.New("KnowledgeLogic.Delete.VectorStore.Delete", i18n.ERROR_INTERNAL, err)
		}

		if err := l.deleteRegisteredMemoryByKnowledgeID(ctx, spaceID, id); err != nil {
			return err
		}

		return nil
	})
}

func (l *KnowledgeLogic) deleteRegisteredMemoryByKnowledgeID(ctx context.Context, spaceID, knowledgeID string) error {
	return l.deleteRegisteredMemoriesByKnowledgeIDs(ctx, spaceID, []string{knowledgeID})
}

func (l *KnowledgeLogic) deleteRegisteredMemoriesByKnowledgeIDs(ctx context.Context, spaceID string, knowledgeIDs []string) error {
	knowledgeIDs = lo.Uniq(lo.Filter(knowledgeIDs, func(item string, _ int) bool {
		return strings.TrimSpace(item) != ""
	}))
	if len(knowledgeIDs) == 0 {
		return nil
	}

	memories, err := l.core.Store().MemoryStore().List(ctx, types.GetMemoryOptions{
		SpaceID:      spaceID,
		KnowledgeIDs: knowledgeIDs,
	}, types.NO_PAGINATION, types.NO_PAGINATION)
	if err != nil && err != sql.ErrNoRows {
		return errors.New("KnowledgeLogic.deleteRegisteredMemoriesByKnowledgeIDs.MemoryStore.List", i18n.ERROR_INTERNAL, err)
	}
	if len(memories) == 0 {
		return nil
	}

	memoriesBySpaceID := lo.GroupBy(memories, func(item types.Memory) string {
		return item.SpaceID
	})
	for memorySpaceID, spaceMemories := range memoriesBySpaceID {
		memoryIDs := lo.Uniq(lo.Map(spaceMemories, func(item types.Memory, _ int) string {
			return item.ID
		}))
		if err := l.core.Store().MemoryBindingStore().DeleteByMemoryIDs(ctx, memorySpaceID, memoryIDs); err != nil {
			return errors.New("KnowledgeLogic.deleteRegisteredMemoriesByKnowledgeIDs.MemoryBindingStore.DeleteByMemoryIDs", i18n.ERROR_INTERNAL, err)
		}
		if err := l.core.Store().MemoryEdgeStore().DeleteByMemoryIDs(ctx, memorySpaceID, memoryIDs); err != nil {
			return errors.New("KnowledgeLogic.deleteRegisteredMemoriesByKnowledgeIDs.MemoryEdgeStore.DeleteByMemoryIDs", i18n.ERROR_INTERNAL, err)
		}
		if err := l.core.Store().MemoryStore().DeleteByIDs(ctx, memorySpaceID, memoryIDs); err != nil {
			return errors.New("KnowledgeLogic.deleteRegisteredMemoriesByKnowledgeIDs.MemoryStore.DeleteByIDs", i18n.ERROR_INTERNAL, err)
		}
	}
	return nil
}

func (l *KnowledgeLogic) Update(spaceID, id string, args types.UpdateKnowledgeArgs) error {
	oldKnowledge, err := l.core.Store().KnowledgeStore().GetKnowledge(l.ctx, spaceID, id)
	if err != nil && err != sql.ErrNoRows {
		return errors.New("KnowledgeLogic.Update.KnowledgeStore.GetKnowledge", i18n.ERROR_INTERNAL, err)
	}

	if oldKnowledge == nil {
		return errors.New("KnowledgeLogic.Update.KnowledgeStore.GetKnowledge", i18n.ERROR_NOT_FOUND, err).Code(http.StatusNotFound)
	}
	if isMemoryBackingKnowledge(oldKnowledge) {
		return errors.New("KnowledgeLogic.Update.MemoryBackingKnowledge", i18n.ERROR_NOT_FOUND, nil).Code(http.StatusNotFound)
	}
	// 只校验本次要写入的 resource。未传该字段时，库里已有的幽灵 id 保持原样。
	if args.Resource != "" {
		if err := l.validateBindableResource(spaceID, args.Resource, false); err != nil {
			return err
		}
	}

	// len == 0 covers an omitted body and an explicit empty string. Encrypting
	// that empty plaintext writes a 32-byte IV ciphertext when encryption is on,
	// and the read path then returns an empty body. Skip the write entirely.
	contentProvided := len(args.Content) > 0
	if contentProvided {
		if args.ContentType == types.KNOWLEDGE_CONTENT_TYPE_BLOCKS {
			blocks, err := editorjs.ParseRawToBlocks(json.RawMessage(args.Content))
			if err != nil {
				return errors.New("KnowledgeLogic.Update.ConvertEditorJSBlocksToRaw", i18n.ERROR_INTERNAL, err)
			}

			blocks.Blocks = editorjs.RemoveFileBlockHost(blocks.Blocks, lo.If(l.core.Cfg().ObjectStorage.S3.UsePathStyle, l.core.Cfg().ObjectStorage.S3.Bucket).Else(""))
			args.Content, err = json.Marshal(blocks)
			if err != nil {
				return errors.New("KnowledgeLogic.Update.ConvertEditorJSBlocksToRaw", i18n.ERROR_INTERNAL, err)
			}
		} else if args.ContentType == types.KNOWLEDGE_CONTENT_TYPE_BLOCKS_V2 {
			var blocks []editorjs.BlockNoteBlock
			if err := json.Unmarshal(json.RawMessage(args.Content), &blocks); err != nil {
				return errors.New("KnowledgeLogic.Update.ParseBlockNoteBlocks", i18n.ERROR_INTERNAL, err)
			}

			blocks = editorjs.RemoveBlockNoteFileBlockHost(blocks, lo.If(l.core.Cfg().ObjectStorage.S3.UsePathStyle, l.core.Cfg().ObjectStorage.S3.Bucket).Else(""))
			args.Content, err = json.Marshal(blocks)
			if err != nil {
				return errors.New("KnowledgeLogic.Update.RemoveBlockNoteFileBlockHost", i18n.ERROR_INTERNAL, err)
			}
		}
	}

	contentChanged := false
	if contentProvided {
		plain, decErr := l.core.DecryptData(oldKnowledge.Content)
		if decErr != nil {
			return errors.New("KnowledgeLogic.Update.DecryptData.oldKnowledge", i18n.ERROR_INTERNAL, decErr)
		}
		if string(args.Content) != string(plain) {
			contentChanged = true
		}
	}

	update := types.UpdateKnowledgeArgs{
		Resource: args.Resource,
		Title:    args.Title,
		Tags:     args.Tags,
		Kind:     args.Kind,
	}
	if contentChanged {
		tagsChanged := false
		if len(args.Tags) != 0 {
			if len(args.Tags) != len(oldKnowledge.Tags) {
				tagsChanged = true
			} else {
				for _, v := range args.Tags {
					matched := false
					for _, vv := range oldKnowledge.Tags {
						if v == vv {
							matched = true
							break
						}
					}
					if !matched {
						tagsChanged = true
						break
					}
				}
			}
		}

		var summary []string
		if !tagsChanged {
			summary = append(summary, "tags")
		}
		summary = append(summary, "content")
		if args.Title == "" {
			summary = append(summary, "title")
		}

		encrypted, encErr := l.core.EncryptData([]byte(args.Content.String()))
		if encErr != nil {
			return errors.New("KnowledgeLogic.Update.EncryptData", i18n.ERROR_INTERNAL, encErr)
		}
		update.Content = encrypted
		update.ContentType = args.ContentType
		update.Stage = types.KNOWLEDGE_STAGE_SUMMARIZE
		update.Summary = strings.Join(summary, ",")
	}

	err = l.core.Store().KnowledgeStore().Update(l.ctx, spaceID, id, update)
	if err != nil {
		return errors.New("KnowledgeLogic.Update.KnowledgeStore.Update", i18n.ERROR_INTERNAL, err)
	}

	if !contentChanged {
		return nil
	}

	go safe.Run(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute*10)
		defer cancel()
		knowledge, err := l.core.Store().KnowledgeStore().GetKnowledge(ctx, spaceID, id)
		if err != nil {
			slog.Error("Failed to get new knowledge after update, knowledge process stopped",
				slog.String("space_id", spaceID),
				slog.String("knowledge_id", id),
				slog.String("error", err.Error()))
			return
		}

		if knowledge.Content, err = l.core.DecryptData(knowledge.Content); err != nil {
			slog.Error("Failed to decrypt knowledge content",
				slog.String("space_id", spaceID),
				slog.String("knowledge_id", id),
				slog.String("error", err.Error()))
			return
		}

		if err = l.processKnowledgeAsync(*knowledge); err != nil {
			slog.Error("Process knowledge async failed",
				slog.String("space_id", knowledge.SpaceID),
				slog.String("knowledge_id", knowledge.ID),
				slog.Any("error", err))
		}
	})

	return nil
}

func (l *KnowledgeLogic) GetQueryRelevanceKnowledges(spaceID, userID, query string, resource *types.ResourceQuery) (types.RAGDocs, []ai.UsageItem, error) {
	var (
		result types.RAGDocs
		usages []ai.UsageItem
	)

	vector, err := l.core.Srv().AI().EmbeddingForQuery(l.ctx, []string{query})
	if err != nil || len(vector.Data) == 0 {
		return types.RAGDocs{}, nil, errors.New("KnowledgeLogic.GetRelevanceKnowledges.AI.EmbeddingForQuery", i18n.ERROR_INTERNAL, err)
	}

	refs, err := l.core.Store().VectorStore().Query(l.ctx, types.GetVectorsOptions{
		SpaceID:  spaceID,
		UserID:   userID,
		Resource: resource,
	}, pgvector.NewVector(vector.Data[0]), 100)
	if err != nil {
		return types.RAGDocs{}, nil, errors.New("KnowledgeLogic.GetRelevanceKnowledges.VectorStore.Query", i18n.ERROR_INTERNAL, err)
	}

	slog.Debug("got query result", slog.String("query", query), slog.Any("result", refs))
	if len(refs) == 0 {
		return types.RAGDocs{}, nil, nil
	}

	// rerank
	var (
		knowledgeIDs       []string
		cosLimit           float32 = 0.5
		highScoreKnowledge []types.QueryResult
	)

	if len(refs) > 10 && refs[0].Cos > 0.5 {
		cosLimit = refs[0].Cos - 0.15
	}
	for i, v := range refs {
		if i > 0 && (v.Cos < cosLimit && v.OriginalLength > 200) {
			if len(result.Refs) > 15 {
				break
			}
			// TODO：more and more verify best ratio
			continue
		}

		if i < 3 {
			highScoreKnowledge = append(highScoreKnowledge, v)
		}

		result.Refs = append(result.Refs, v)
	}

	result.Refs = lo.UniqBy(result.Refs, func(item types.QueryResult) string {
		return item.KnowledgeID
	})

	for _, v := range result.Refs {
		knowledgeIDs = append(knowledgeIDs, v.KnowledgeID)
	}

	knowledges, err := l.core.Store().KnowledgeStore().ListKnowledges(l.ctx, types.GetKnowledgeOptions{
		IDs:      knowledgeIDs,
		SpaceID:  spaceID,
		UserID:   userID,
		Resource: resource,
	}, 1, 100)
	if err != nil && err != sql.ErrNoRows {
		return types.RAGDocs{}, nil, errors.New("KnowledgeLogic.Query.KnowledgeStore.ListKnowledge", i18n.ERROR_INTERNAL, err)
	}

	for _, v := range knowledges {
		if v.Content, err = l.core.DecryptData(v.Content); err != nil {
			return types.RAGDocs{}, nil, errors.New("KnowledgeLogic.Query.DecryptData", i18n.ERROR_INTERNAL, err)
		}

		if v.ContentType == types.KNOWLEDGE_CONTENT_TYPE_BLOCKS || v.ContentType == types.KNOWLEDGE_CONTENT_TYPE_BLOCKS_V2 {
			content, err := editorjs.ConvertKnowledgeRawToMarkdown(v.ContentType, v.Content)
			if err != nil {
				slog.Error("Failed to convert knowledge content to markdown", slog.String("knowledge_id", v.ID), slog.String("error", err.Error()))
				continue
			}

			v.ContentType = types.KNOWLEDGE_CONTENT_TYPE_MARKDOWN
			v.Content = types.KnowledgeContent(content)
		}
	}

	slog.Debug("match knowledges", slog.String("query", query), slog.Any("resource", resource), slog.Int("knowledge_length", len(knowledges)))
	if len(knowledges) == 0 {
		// return nil, errors.New("KnowledgeLogic.Query.KnowledgeStore.ListKnowledge.nil", i18n.ERROR_LOGIC_VECTOR_DB_NOT_MATCHED_CONTENT_DB, nil)
		return result, usages, nil
	}

	rankList, usage, err := l.core.Rerank(query, knowledges)
	if err != nil {
		slog.Error("Failed to request rerank api", slog.String("error", err.Error()))
		// return result, usage, errors.New("KnowledgeLogic.Query.Rerank", i18n.ERROR_INTERNAL, err)
		rankList = knowledges
	}

	// TODO: improve: map index
	for _, v := range highScoreKnowledge {
		_, exist := lo.Find(rankList, func(item *types.Knowledge) bool {
			return item.ID == v.KnowledgeID
		})
		if !exist {
			result, exist := lo.Find(knowledges, func(item *types.Knowledge) bool {
				return item.ID == v.KnowledgeID
			})
			if exist {
				rankList = append(rankList, result)
			}
		}
	}

	slog.Debug("rerank result", slog.Int("knowledge_length", len(rankList)))

	if usage != nil {
		usages = append(usages, ai.UsageItem{
			Usage: ai.Usage{
				Model: usage.Model,
				Usage: &openai.Usage{
					PromptTokens: usage.Usage.PromptTokens,
				},
			},
			Subject: types.USAGE_SUB_TYPE_RERANK,
		})
	}

	if result.Docs, err = l.core.AppendKnowledgeContentToDocs(result.Docs, rankList); err != nil {
		return result, usages, errors.New("KnowledgeLogic.Query.AppendKnowledgeContentToDocs", i18n.ERROR_INTERNAL, err)
	}

	return result, usages, nil
}

type KnowledgeQueryResult struct {
	Refs    []types.QueryResult `json:"-"`
	Message string              `json:"message"`
}

func (l *KnowledgeLogic) Query(spaceID, agent string, resource *types.ResourceQuery, query string) (*KnowledgeQueryResult, error) {
	msgArgs := &types.ChatMessage{
		ID:        utils.GenUniqIDStr(),
		UserID:    l.GetUserInfo().User,
		SpaceID:   spaceID,
		SessionID: "", // session 为空则表示为 query
		Message:   query,
		MsgType:   types.MESSAGE_TYPE_TEXT,
		SendTime:  time.Now().Unix(),
		Role:      types.USER_ROLE_USER,
		Complete:  types.MESSAGE_PROGRESS_COMPLETE,
	}

	if err := l.core.Store().ChatMessageStore().Create(l.ctx, msgArgs); err != nil {
		return nil, errors.New("KnowledgeLogic.Query.ChatMessageStore.Create", i18n.ERROR_INTERNAL, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute*3)
	defer cancel()

	var (
		responseChan = make(chan types.MessageContent, 1)
		receiver     = NewQueryReceiver(ctx, l.core, responseChan)

		result = &KnowledgeQueryResult{}
		err    error
	)

	containsAgent := types.FilterAgent(msgArgs.Message)
	if containsAgent == types.AGENT_TYPE_NONE {
		containsAgent = agent
	}

	// check agents call
	switch containsAgent {
	case types.AGENT_TYPE_BUTLER:
		err = ButlerHandle(l.core, receiver, msgArgs, &types.AICallOptions{
			GenMode:        types.GEN_MODE_NORMAL,
			EnableThinking: false,
		})
		if err != nil {
			slog.Error("Failed to handle butler message", slog.String("msg_id", msgArgs.ID), slog.String("error", err.Error()))
		}
	case types.AGENT_TYPE_JOURNAL:
		err = JournalHandle(l.core, receiver, msgArgs, &types.AICallOptions{
			GenMode:        types.GEN_MODE_NORMAL,
			EnableThinking: false,
		})
		if err != nil {
			slog.Error("Failed to handle journal message", slog.String("msg_id", msgArgs.ID), slog.String("error", err.Error()))
		}
	default:
		err = ChatHandle(l.core, receiver, msgArgs, &types.AICallOptions{
			GenMode:         types.GEN_MODE_NORMAL,
			EnableThinking:  false,
			EnableKnowledge: true,
		})
		if err != nil {
			slog.Error("Failed to handle message", slog.String("msg_id", msgArgs.ID), slog.String("error", err.Error()))
		}
	}

	if err != nil {
		return nil, err
	}

	queryResult := <-responseChan
	if queryResult != nil {
		result.Message = string(queryResult.Bytes())
	}

	return result, nil
}

type BlockFile struct {
	File struct {
		Url string `json:"url"`
	} `json:"file"`
}

func filterKnowledgeFiles(content types.KnowledgeContent) ([]string, error) {
	var parsedData types.BlockContent
	if err := json.Unmarshal(content, &parsedData); err != nil {
		// TODO: support markdown
		return nil, errors.New("updateFilesUploaded.ParseContentBlocks", i18n.ERROR_INTERNAL, err)
	}

	var files []string
	for _, v := range parsedData.Blocks {
		if v.Type != "image" && v.Type != "video" {
			continue
		}

		var img BlockFile
		if err := json.Unmarshal(v.Data, &img); err != nil {
			return nil, errors.New("updateFilesUploaded.ParseImageBlock", i18n.ERROR_INTERNAL, err)
		}

		if img.File.Url != "" {
			files = append(files, img.File.Url)
		}
	}

	return files, nil
}

func filterBlockNoteKnowledgeFiles(content types.KnowledgeContent) ([]string, error) {
	var blocks []editorjs.BlockNoteBlock
	if err := json.Unmarshal(content, &blocks); err != nil {
		return nil, errors.New("filterBlockNoteKnowledgeFiles.ParseContentBlocks", i18n.ERROR_INTERNAL, err)
	}

	return editorjs.ExtractBlockNoteFileURLs(blocks), nil
}

func UpdateFilesUploaded(ctx context.Context, core *core.Core, spaceID string, content types.KnowledgeContent, contentType types.KnowledgeContentType) error {
	paths, err := parseKnowledgeFilesPath(core, content, contentType)
	if err != nil {
		return errors.Trace("UpdateFilesUploaded", err)
	}

	if err := core.Store().FileManagementStore().UpdateStatus(ctx, spaceID, paths, types.FILE_UPLOAD_STATUS_UPLOADED); err != nil {
		return errors.New("UpdateFilesUploaded.FileManagementStore.UpdateStatus", i18n.ERROR_INTERNAL, err)
	}
	return nil
}

func parseKnowledgeFilesPath(core *core.Core, content types.KnowledgeContent, contentType types.KnowledgeContentType) ([]string, error) {
	var (
		files []string
		err   error
	)
	if contentType == types.KNOWLEDGE_CONTENT_TYPE_BLOCKS_V2 {
		files, err = filterBlockNoteKnowledgeFiles(content)
	} else {
		files, err = filterKnowledgeFiles(content)
	}
	if err != nil {
		return nil, err
	}

	if len(files) == 0 {
		return nil, nil
	}

	paths := lo.Map(files, func(item string, _ int) string {
		parsed, err := url.Parse(item)
		if err != nil {
			return item
		}
		return parsed.RequestURI()
	})

	return paths, nil
}

func UpdateFilesToDelete(ctx context.Context, core *core.Core, spaceID string, content types.KnowledgeContent, contentType types.KnowledgeContentType) error {
	paths, err := parseKnowledgeFilesPath(core, content, contentType)
	if err != nil {
		return errors.Trace("UpdateFilesToDelete", err)
	}
	if err := core.Store().FileManagementStore().UpdateStatus(ctx, spaceID, paths, types.FILE_UPLOAD_STATUS_NEED_TO_DELETE); err != nil {
		return errors.New("UpdateFilesToDelete.FileManagementStore.UpdateStatus", i18n.ERROR_INTERNAL, err)
	}
	return nil
}

func (l *KnowledgeLogic) insertContent(isSync bool, autoRegisterMemory bool, spaceID, resource string, kind types.KnowledgeKind, content types.KnowledgeContent, contentType types.KnowledgeContentType, source types.KnowledgeSource, sourceRef string, allowMemoryBacking bool) (string, error) {
	if resource == "" {
		resource = types.DEFAULT_RESOURCE
	}
	if err := l.validateBindableResource(spaceID, resource, allowMemoryBacking); err != nil {
		return "", err
	}

	var (
		err         error
		encryptData []byte
	)

	if contentType == types.KNOWLEDGE_CONTENT_TYPE_BLOCKS {
		block, err := editorjs.ParseRawToBlocks(json.RawMessage(content))
		if err != nil {
			return "", errors.New("KnowledgeLogic.insertContent.ParseRawToBlocks", i18n.ERROR_INTERNAL, err)
		}

		block.Blocks = editorjs.RemoveFileBlockHost(block.Blocks, lo.If(l.core.Cfg().ObjectStorage.S3.UsePathStyle, l.core.Cfg().ObjectStorage.S3.Bucket).Else(""))
		content, err = json.Marshal(block)
		if err != nil {
			return "", errors.New("KnowledgeLogic.insertContent.RemoveFileBlockHost", i18n.ERROR_INTERNAL, err)
		}
	} else if contentType == types.KNOWLEDGE_CONTENT_TYPE_BLOCKS_V2 {
		var blocks []editorjs.BlockNoteBlock
		if err := json.Unmarshal(json.RawMessage(content), &blocks); err != nil {
			return "", errors.New("KnowledgeLogic.insertContent.ParseBlockNoteBlocks", i18n.ERROR_INTERNAL, err)
		}

		blocks = editorjs.RemoveBlockNoteFileBlockHost(blocks, lo.If(l.core.Cfg().ObjectStorage.S3.UsePathStyle, l.core.Cfg().ObjectStorage.S3.Bucket).Else(""))
		content, err = json.Marshal(blocks)
		if err != nil {
			return "", errors.New("KnowledgeLogic.insertContent.RemoveBlockNoteFileBlockHost", i18n.ERROR_INTERNAL, err)
		}
	}

	if encryptData, err = l.core.EncryptData([]byte(content.String())); err != nil {
		return "", errors.New("KnowledgeLogic.InsertContent.EncryptDatae", i18n.ERROR_INTERNAL, err)
	}

	knowledgeID := utils.GenRandomID()
	user := l.GetUserInfo()
	knowledge := types.Knowledge{
		ID:          knowledgeID,
		SpaceID:     spaceID,
		UserID:      user.User,
		Resource:    resource,
		Content:     encryptData,
		ContentType: contentType,
		Kind:        kind,
		Source:      source.String(),
		SourceRef:   sourceRef,
		Stage:       types.KNOWLEDGE_STAGE_SUMMARIZE,
		MaybeDate:   time.Now().Local().Format("2006-01-02 15:04"),
		CreatedAt:   time.Now().Unix(),
		UpdatedAt:   time.Now().Unix(),
	}

	// 根据resource计算过期时间
	if resource != "" && resource != types.DEFAULT_RESOURCE {
		knowledge.ExpiredAt = l.calculateExpiredAtByResource(spaceID, resource, knowledge.CreatedAt)
	}

	err = l.core.Store().KnowledgeStore().Create(l.ctx, knowledge)
	if err != nil {
		return "", errors.New("KnowledgeLogic.InsertContent.Store.KnowledgeStore.Create", i18n.ERROR_INTERNAL, err)
	}

	if autoRegisterMemory {
		if _, err = NewMemoryLogic(l.ctx, l.core).RegisterKnowledgeMemory(spaceID, &knowledge, knowledgeSourceToMemoryAuthor(source), knowledgeSourceToMemorySource(source), sourceRef); err != nil {
			return "", errors.New("KnowledgeLogic.InsertContent.MemoryLogic.RegisterKnowledgeMemory", i18n.ERROR_INTERNAL, err)
		}
	}

	knowledge.Content = content
	if isSync {
		if err = l.processKnowledgeAsync(knowledge); err != nil {
			return knowledgeID, errors.Trace("KnowledgeLogic.InsertContent", err)
		}
	} else {
		go safe.Run(func() {
			if err = l.processKnowledgeAsync(knowledge); err != nil {
				slog.Error("Process knowledge async failed",
					slog.String("space_id", knowledge.SpaceID),
					slog.String("knowledge_id", knowledge.ID),
					slog.Any("error", err))
			}
		})
	}

	if contentType == types.KNOWLEDGE_CONTENT_TYPE_BLOCKS || contentType == types.KNOWLEDGE_CONTENT_TYPE_BLOCKS_V2 {
		go safe.Run(func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second*5)
			defer cancel()
			if err := UpdateFilesUploaded(ctx, l.core, spaceID, content, contentType); err != nil {
				slog.Error("Failed to update files uploaded status", slog.String("space_id", spaceID), slog.Any("error", err))
			}
		})
	}

	return knowledgeID, nil
}

const (
	InserTypeSync  = true
	InserTypeAsync = false
)

func (l *KnowledgeLogic) InsertContentAsync(spaceID, resource string, kind types.KnowledgeKind, content types.KnowledgeContent, contentType types.KnowledgeContentType) (string, error) {
	return l.insertContent(InserTypeAsync, false, spaceID, resource, kind, content, contentType, types.KNOWLEDGE_SOURCE_PLATFORM, "", false)
}

func (l *KnowledgeLogic) InsertContentAsyncWithSource(spaceID, resource string, kind types.KnowledgeKind, content types.KnowledgeContent, contentType types.KnowledgeContentType, source types.KnowledgeSource, sourceRef string) (string, error) {
	return l.insertContent(InserTypeAsync, false, spaceID, resource, kind, content, contentType, source, sourceRef, false)
}

func (l *KnowledgeLogic) InsertContentAsyncWithSourceWithoutMemory(spaceID, resource string, kind types.KnowledgeKind, content types.KnowledgeContent, contentType types.KnowledgeContentType, source types.KnowledgeSource, sourceRef string) (string, error) {
	// 记忆层自己的背板写入仍走这里。对外的 knowledge 创建不开放这条豁免。
	return l.insertContent(InserTypeAsync, false, spaceID, resource, kind, content, contentType, source, sourceRef, true)
}

func (l *KnowledgeLogic) InsertContent(spaceID, resource string, kind types.KnowledgeKind, content types.KnowledgeContent, contentType types.KnowledgeContentType) (string, error) {
	return l.insertContent(InserTypeSync, false, spaceID, resource, kind, content, contentType, types.KNOWLEDGE_SOURCE_PLATFORM, "", false)
	// sw := mark.NewSensitiveWork()
	// content = sw.Do(content)

	// // flow start
	// summary, err := l.core.Srv().AI().Summarize(l.ctx, &content)
	// if err != nil {
	// 	return knowledgeID, errors.New("KnowledgeLogic.AI.Summarize", i18n.ERROR_INTERNAL, err)
	// }

	// slog.Debug("knowledge summary result", slog.Any("result", summary))

	// if summary.DateTime == "" {
	// 	summary.DateTime = knowledge.MaybeDate
	// }

	// if summary.Summary == "" {
	// 	summary.Summary = content
	// }

	// embeddingContent := summary.Summary
	// summary.Summary = sw.Undo(summary.Summary)
	// summary.Summary = summary.Title + "\n" + summary.Summary

	// if err = l.core.Store().KnowledgeStore().FinishedStageSummarize(l.ctx, spaceID, knowledgeID, summary); err != nil {
	// 	return knowledgeID, errors.New("KnowledgeLogic.KnowledgeStore.FinishedStageSummarize", i18n.ERROR_INTERNAL, err)
	// }

	// vector, err := l.core.Srv().AI().EmbeddingForDocument(l.ctx, "", embeddingContent)
	// if err != nil {
	// 	return knowledgeID, errors.New("KnowledgeLogic.AI.EmbeddingForDocument", i18n.ERROR_INTERNAL, err)
	// }

	// err = l.core.Store().Transaction(l.ctx, func(ctx context.Context) error {
	// 	err := l.core.Store().VectorStore().Create(ctx, types.Vector{
	// 		ID:        knowledgeID,
	// 		SpaceID:   spaceID,
	// 		UserID:    user.User,
	// 		Embedding: pgvector.NewVector(vector),
	// 		Resource:  resource,
	// 	})
	// 	if err != nil {
	// 		return errors.New("KnowledgeLogic.VectorStore.Create", i18n.ERROR_INTERNAL, err)
	// 	}

	// 	if err = l.core.Store().KnowledgeStore().FinishedStageEmbedding(ctx, spaceID, knowledgeID); err != nil {
	// 		return errors.New("KnowledgeLogic.KnowledgeStore.FinishedStageEmbedding", i18n.ERROR_INTERNAL, err)
	// 	}

	// 	return nil
	// })
	// return knowledgeID, err
}

func (l *KnowledgeLogic) processKnowledgeAsync(knowledge types.Knowledge) error {
	ctx, cancel := context.WithTimeout(l.ctx, time.Minute*2)
	defer cancel()
	respChan := process.NewSummaryRequest(knowledge)
	if respChan == nil {
		return errors.New("KnowledgeLogic.processKnowledgeAsync.NewSummaryRequest", i18n.ERROR_INTERNAL, fmt.Errorf("unexpected, process wrong"))
	}
	select {
	case <-ctx.Done():
		return errors.New("KnowledgeLogic.processKnowledgeAsync.Summary.ctx", i18n.ERROR_INTERNAL, ctx.Err())
	case req := <-respChan:
		if req.Err != nil {
			return errors.New("KnowledgeLogic.processKnowledgeAsync.Summary.Result", i18n.ERROR_INTERNAL, req.Err)
		}
	}

	{
		knowledge, err := l.core.Store().KnowledgeStore().GetKnowledge(ctx, knowledge.SpaceID, knowledge.ID)
		if err != nil {
			return errors.New("KnowledgeLogic.processKnowledgeAsync.KnowledgeStore.GetKnowledge", i18n.ERROR_INTERNAL, err)
		}

		ctx, cancel := context.WithTimeout(l.ctx, time.Minute*2)
		defer cancel()
		respChan := process.NewEmbeddingRequest(*knowledge)
		if respChan == nil {
			return errors.New("KnowledgeLogic.processKnowledgeAsync.NewEmbeddingRequest", i18n.ERROR_INTERNAL, fmt.Errorf("unexpected, process wrong"))
		}
		select {
		case <-ctx.Done():
			return errors.New("KnowledgeLogic.processKnowledgeAsync.Embedding.ctx", i18n.ERROR_INTERNAL, ctx.Err())
		case req := <-respChan:
			if req.Err != nil {
				return errors.New("KnowledgeLogic.processKnowledgeAsync.Embedding.Result", i18n.ERROR_INTERNAL, req.Err)
			}
		}
	}

	return nil
}

// validateBindableResource 校验即将写入的 knowledge.resource。
// 空值和默认分类 knowledge 是虚拟分类，不必先有表行。
// 其它 id 必须已经在当前空间的 resource 表中。显式再写同一个不存在的 id 也拒绝。
// allowMemoryBacking 只给记忆层内部写入使用。
func (l *KnowledgeLogic) validateBindableResource(spaceID, resource string, allowMemoryBacking bool) error {
	if resource == "" || resource == types.DEFAULT_RESOURCE {
		return nil
	}
	if resource == types.MEMORY_BACKING_RESOURCE {
		if allowMemoryBacking {
			return nil
		}
		return errors.New("KnowledgeLogic.validateBindableResource", i18n.ERROR_NOT_FOUND, fmt.Errorf("resource is not allowed")).Code(http.StatusNotFound)
	}

	row, err := l.core.Store().ResourceStore().GetResource(l.ctx, spaceID, resource)
	if err != nil && err != sql.ErrNoRows {
		return errors.New("KnowledgeLogic.validateBindableResource.GetResource", i18n.ERROR_INTERNAL, err)
	}
	if row == nil {
		return errors.New("KnowledgeLogic.validateBindableResource", i18n.ERROR_NOT_FOUND, fmt.Errorf("resource not found")).Code(http.StatusNotFound)
	}
	return nil
}

// calculateExpiredAtByResource 根据resource的cycle计算过期时间
func (l *KnowledgeLogic) calculateExpiredAtByResource(spaceID, resourceID string, createdAt int64) int64 {
	// 获取resource信息
	resource, err := l.core.Store().ResourceStore().GetResource(l.ctx, spaceID, resourceID)
	if err != nil {
		return 0 // 如果获取失败，默认不过期
	}

	return types.CalculateExpiredAt(createdAt, resource.Cycle)
}
