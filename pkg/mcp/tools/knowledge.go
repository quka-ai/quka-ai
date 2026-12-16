package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/samber/lo"

	"github.com/quka-ai/quka-ai/app/core"
	v1 "github.com/quka-ai/quka-ai/app/logic/v1"
	"github.com/quka-ai/quka-ai/pkg/mcp/auth"
	"github.com/quka-ai/quka-ai/pkg/mcp/redact"
	"github.com/quka-ai/quka-ai/pkg/types"
	"github.com/quka-ai/quka-ai/pkg/utils/editorjs"
)

// mcpKnowledgeContentByteLimit is the plaintext cap for MCP create/update.
// It is Go len(content) on the UTF-8 string before encryption: 500×1000,
// matching this repo's decimal KB (the agent tool calls 100000 "100KB").
// Title, tags, resource and id are not counted. Do not use 512000, rune
// counts, ciphertext length, or remote object size.
const mcpKnowledgeContentByteLimit = 500_000

// CreateKnowledgeInput 创建知识的输入参数
type CreateKnowledgeInput struct {
	Content     string   `json:"content" jsonschema:"The content of the knowledge (markdown or plain text)"`
	ContentType string   `json:"content_type,omitempty" jsonschema:"Content format type (markdown or blocks)"`
	Resource    string   `json:"resource,omitempty" jsonschema:"Resource id. This argument wins over the X-Resource header; the header is used only when resource is omitted. Omit it or pass knowledge to bind the virtual default category, which is not a stored row. A non-default id must already exist. __memory__ is not allowed."`
	Kind        string   `json:"kind,omitempty" jsonschema:"Type of knowledge (text, image, video, or url)"`
	Title       string   `json:"title,omitempty" jsonschema:"Optional title for the knowledge"`
	Tags        []string `json:"tags,omitempty" jsonschema:"Optional tags for categorization"`
}

// CreateKnowledgeOutput 创建知识的输出结果
type CreateKnowledgeOutput struct {
	ID      string `json:"id"`
	Status  string `json:"status"`
	Message string `json:"message"`
}

// CreateKnowledgeHandler 创建知识的处理器
type CreateKnowledgeHandler struct {
	core *core.Core
}

// NewCreateKnowledgeHandler 创建新的知识创建处理器
func NewCreateKnowledgeHandler(core *core.Core) *CreateKnowledgeHandler {
	return &CreateKnowledgeHandler{core: core}
}

// Handle 处理创建知识请求
func (h *CreateKnowledgeHandler) Handle(
	ctx context.Context,
	req *mcp.CallToolRequest,
	args CreateKnowledgeInput,
) (*mcp.CallToolResult, CreateKnowledgeOutput, error) {
	// 从 context 获取认证信息（由 auth middleware 注入）
	userCtx, ok := auth.GetUserContext(ctx)
	if !ok {
		return nil, CreateKnowledgeOutput{}, fmt.Errorf("user context not found")
	}

	spaceID := userCtx.Field("space_id")
	if err := requireMCPEditPermission(ctx, h.core, userCtx.User, spaceID); err != nil {
		return nil, CreateKnowledgeOutput{}, err
	}
	if err := rejectOversizeKnowledgeContent(len(args.Content)); err != nil {
		return nil, CreateKnowledgeOutput{}, err
	}

	// 转换 content type
	contentType := types.StringToKnowledgeContentType(args.ContentType)
	if contentType == types.KNOWLEDGE_CONTENT_TYPE_UNKNOWN {
		contentType = types.KNOWLEDGE_CONTENT_TYPE_MARKDOWN
	}

	// 准备内容
	content := types.KnowledgeContent(args.Content)

	// 调用 KnowledgeLogic 创建知识
	logic := v1.NewKnowledgeLogic(ctx, h.core)
	id, err := logic.InsertContentAsyncWithSource(
		spaceID,
		lo.If(args.Resource != "", args.Resource).Else(userCtx.Field("resource")),
		types.KindNewFromString(args.Kind),
		content,
		contentType,
		types.KNOWLEDGE_SOURCE_MCP,
		"",
	)
	if err != nil {
		return nil, CreateKnowledgeOutput{}, err
	}

	// 返回结果
	output := CreateKnowledgeOutput{
		ID:      id,
		Status:  "processing",
		Message: "Knowledge created successfully, processing in background",
	}

	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: "Knowledge created: " + id},
		},
	}, output, nil
}

// GetKnowledgeInput 获取知识的输入参数
type GetKnowledgeInput struct {
	ID string `json:"id" jsonschema:"The unique identifier of the knowledge to retrieve"`
}

// GetKnowledgeOutput 获取知识的输出
type GetKnowledgeOutput struct {
	ID          string   `json:"id"`
	Content     string   `json:"content"`
	ContentType string   `json:"content_type"`
	Kind        string   `json:"kind"`
	Title       string   `json:"title,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	CreatedAt   int64    `json:"created_at"`
	UpdatedAt   int64    `json:"updated_at"`
	// Redaction fields are set only when author $hidden[plaintext] was replaced.
	RedactionSessionID string `json:"redaction_session_id,omitempty"`
	RedactionOccurred  bool   `json:"redaction_occurred,omitempty"`
	RedactionCount     int    `json:"redaction_count,omitempty"`
}

// GetKnowledgeHandler 处理获取知识请求
type GetKnowledgeHandler struct {
	core *core.Core
}

// NewGetKnowledgeHandler 创建新的获取知识处理器
func NewGetKnowledgeHandler(core *core.Core) *GetKnowledgeHandler {
	return &GetKnowledgeHandler{core: core}
}

// Handle 处理获取知识请求
func (h *GetKnowledgeHandler) Handle(
	ctx context.Context,
	req *mcp.CallToolRequest,
	args GetKnowledgeInput,
) (*mcp.CallToolResult, GetKnowledgeOutput, error) {
	// 从 context 获取认证信息
	userCtx, ok := auth.GetUserContext(ctx)
	if !ok {
		return nil, GetKnowledgeOutput{}, fmt.Errorf("user context not found")
	}

	// 验证 ID
	if args.ID == "" {
		return nil, GetKnowledgeOutput{}, fmt.Errorf("knowledge ID is required")
	}

	// 调用 KnowledgeLogic 获取知识
	logic := v1.NewKnowledgeLogic(ctx, h.core)
	knowledge, err := logic.GetKnowledge(userCtx.Field("space_id"), args.ID)
	if err != nil {
		return nil, GetKnowledgeOutput{}, fmt.Errorf("failed to get knowledge: %w", err)
	}

	if knowledge == nil {
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: "knowledge not found: " + args.ID},
			},
		}, GetKnowledgeOutput{}, nil
	}

	if knowledge.ContentType == types.KNOWLEDGE_CONTENT_TYPE_BLOCKS {
		blocks, err := editorjs.ParseRawToBlocks(json.RawMessage(knowledge.Content))
		if err != nil {
			slog.Error("Failed to parse editor blocks", slog.String("knowledge_id", knowledge.ID), slog.String("error", err.Error()))
		}

		if len(blocks.Blocks) > 6 {
			blocks.Blocks = blocks.Blocks[:6]
		}

		knowledge.ContentType = types.KNOWLEDGE_CONTENT_TYPE_MARKDOWN
		knowledge.Content, err = editorjs.ConvertEditorJSBlocksToMarkdown(blocks.Blocks)
		if err != nil {
			slog.Error("Failed to convert editor blocks to markdown", slog.String("knowledge_id", knowledge.ID), slog.String("error", err.Error()))
		}
	} else if knowledge.ContentType == types.KNOWLEDGE_CONTENT_TYPE_BLOCKS_V2 {
		var blocks []editorjs.BlockNoteBlock
		if err := json.Unmarshal(json.RawMessage(knowledge.Content), &blocks); err != nil {
			slog.Error("Failed to parse blocknote blocks", slog.String("knowledge_id", knowledge.ID), slog.String("error", err.Error()))
		}

		if len(blocks) > 6 {
			blocks = blocks[:6]
		}

		knowledge.ContentType = types.KNOWLEDGE_CONTENT_TYPE_MARKDOWN
		knowledge.Content = types.KnowledgeContent(editorjs.ConvertBlockNoteBlocksToMarkdown(blocks))
	}

	redacted, err := redact.Apply(ctx, h.core, userCtx.User, userCtx.Field("space_id"), string(knowledge.Content))
	if err != nil {
		slog.Error("mcp get_knowledge redaction failed", slog.String("knowledge_id", knowledge.ID), slog.String("reason", "redaction"))
		return nil, GetKnowledgeOutput{}, err
	}

	// 构建输出
	output := GetKnowledgeOutput{
		ID:                 knowledge.ID,
		Content:            redacted.Content,
		ContentType:        string(knowledge.ContentType),
		Kind:               knowledge.Kind.String(),
		CreatedAt:          knowledge.CreatedAt,
		UpdatedAt:          knowledge.UpdatedAt,
		RedactionSessionID: redacted.SessionID,
		RedactionOccurred:  redacted.Occurred,
		RedactionCount:     redacted.Count,
	}

	// 格式化内容用于显示
	displayContent := fmt.Sprintf("# Knowledge: %s\n\n**ID**: %s\n**Type**: %s\n**Created**: %s\n\n---\n\n%s",
		args.ID,
		knowledge.ID,
		knowledge.Kind.String(),
		formatTimestamp(knowledge.CreatedAt),
		redacted.Content,
	)

	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: displayContent},
		},
	}, output, nil
}

// formatTimestamp 格式化时间戳
func formatTimestamp(ts int64) string {
	if ts == 0 {
		return "N/A"
	}
	return fmt.Sprintf("%d", ts)
}

// RegisterCreateKnowledgeTool 注册 create_knowledge 工具
func RegisterCreateKnowledgeTool(server *mcp.Server, core *core.Core) {
	handler := NewCreateKnowledgeHandler(core)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "create_knowledge",
		Description: "Create a new knowledge entry in QukaAI. The knowledge will be processed asynchronously (summarization and embedding) in the background. IMPORTANT: Content must be in standard markdown format with proper structure (headings, lists, code blocks, etc.). Requires PermissionEdit in the space (chief, admin, or editor). Content is limited to 500000 UTF-8 bytes before encryption; longer content is rejected and not truncated. resource is a resource id and wins over the X-Resource header; the header is used only when resource is omitted. Omit resource or pass knowledge to bind the virtual default category, which is not stored as a row. A non-default id must already exist, or the call is rejected so you can list_resources or create_resource first. resource __memory__ is not allowed. Space comes only from the authenticated context.",
	}, handler.Handle)
}

// RegisterGetKnowledgeTool 注册 get_knowledge 工具
func RegisterGetKnowledgeTool(server *mcp.Server, core *core.Core) {
	handler := NewGetKnowledgeHandler(core)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_knowledge",
		Description: "Retrieve a knowledge entry by its ID. Returns the full content and metadata of the knowledge. Author $hidden[text] markers are replaced with $hidden[ref:...] before the response is sent. When redaction_session_id is present, call request_sensitive_reveal with the final answer. Do not try to restore the hidden text.",
	}, handler.Handle)
}
