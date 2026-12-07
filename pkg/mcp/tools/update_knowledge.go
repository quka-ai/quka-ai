package tools

import (
	"context"
	"fmt"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/quka-ai/quka-ai/app/core"
	"github.com/quka-ai/quka-ai/app/core/srv"
	v1 "github.com/quka-ai/quka-ai/app/logic/v1"
	"github.com/quka-ai/quka-ai/pkg/errors"
	"github.com/quka-ai/quka-ai/pkg/i18n"
	"github.com/quka-ai/quka-ai/pkg/mcp/auth"
	"github.com/quka-ai/quka-ai/pkg/types"
)

// UpdateKnowledgeInput is a partial update. id is required. At least one of
// content, title, tags, or resource must be set. content replaces the whole
// markdown body. An empty content string leaves the stored body unchanged.
type UpdateKnowledgeInput struct {
	ID       string   `json:"id" jsonschema:"Knowledge ID to update"`
	Content  string   `json:"content,omitempty" jsonschema:"Full markdown replacement of the body. Omit or leave empty to keep the stored body. Limited to 500000 UTF-8 bytes."`
	Title    string   `json:"title,omitempty" jsonschema:"Replacement title. Not counted toward the content byte limit."`
	Tags     []string `json:"tags,omitempty" jsonschema:"Replacement tags. Not counted toward the content byte limit."`
	Resource string   `json:"resource,omitempty" jsonschema:"Resource id to bind. Omit it to leave the stored binding unchanged, even when that id is no longer in the table. Pass knowledge for the virtual default category, which is not a stored row. Any other id must already exist; writing a missing id, including the same missing id again, is rejected. This argument is the only rebind input; an omitted value does not read X-Resource. __memory__ is not allowed. Not counted toward the content byte limit."`
}

// UpdateKnowledgeOutput does not include the knowledge body. Callers that
// need the text must call get_knowledge, and must not write a blocks preview back.
type UpdateKnowledgeOutput struct {
	ID            string   `json:"id"`
	Status        string   `json:"status"`
	UpdatedFields []string `json:"updated_fields"`
	Message       string   `json:"message"`
}

// UpdateKnowledgeHandler updates one knowledge entry the caller authored.
type UpdateKnowledgeHandler struct {
	core *core.Core
}

// NewUpdateKnowledgeHandler creates an update handler.
func NewUpdateKnowledgeHandler(core *core.Core) *UpdateKnowledgeHandler {
	return &UpdateKnowledgeHandler{core: core}
}

// Handle updates title, tags, resource, and/or the full markdown body.
// Membership is already enforced by MCP auth. This handler additionally
// requires the caller to be the author, including when the author is a viewer.
func (h *UpdateKnowledgeHandler) Handle(
	ctx context.Context,
	_ *mcp.CallToolRequest,
	args UpdateKnowledgeInput,
) (*mcp.CallToolResult, UpdateKnowledgeOutput, error) {
	userCtx, ok := auth.GetUserContext(ctx)
	if !ok {
		return nil, UpdateKnowledgeOutput{}, fmt.Errorf("user context not found")
	}
	if args.ID == "" {
		return nil, UpdateKnowledgeOutput{}, errors.New("mcp.update_knowledge.id", i18n.ERROR_INVALIDARGUMENT, fmt.Errorf("knowledge id is required")).Code(http.StatusBadRequest)
	}
	if args.Resource == types.MEMORY_BACKING_RESOURCE {
		return nil, UpdateKnowledgeOutput{}, errors.New("mcp.update_knowledge.resource", i18n.ERROR_INVALIDARGUMENT, fmt.Errorf("resource is not allowed")).Code(http.StatusBadRequest)
	}

	hasContent := len(args.Content) > 0
	hasTitle := args.Title != ""
	hasTags := len(args.Tags) > 0
	hasResource := args.Resource != ""
	if !hasContent && !hasTitle && !hasTags && !hasResource {
		return nil, UpdateKnowledgeOutput{}, errors.New("mcp.update_knowledge.fields", i18n.ERROR_INVALIDARGUMENT, fmt.Errorf("at least one of content, title, tags, or resource is required")).Code(http.StatusBadRequest)
	}
	if hasContent {
		if err := rejectOversizeKnowledgeContent(len(args.Content)); err != nil {
			return nil, UpdateKnowledgeOutput{}, err
		}
	}

	spaceID := userCtx.Field("space_id")
	logic := v1.NewKnowledgeLogic(ctx, h.core)
	existing, err := logic.GetKnowledge(spaceID, args.ID)
	if err != nil {
		return nil, UpdateKnowledgeOutput{}, err
	}
	if existing.UserID != userCtx.User {
		return nil, UpdateKnowledgeOutput{}, errors.New("mcp.update_knowledge.author", i18n.ERROR_PERMISSION_DENIED, fmt.Errorf("permission denied: only the author can update this knowledge")).Code(http.StatusForbidden)
	}

	updateArgs := types.UpdateKnowledgeArgs{}
	fields := make([]string, 0, 4)
	contentChanged := false
	if hasContent {
		// Compare against the stored plaintext, not the presigned get view.
		// KnowledgeLogic.Update uses the same bytes to decide whether to reprocess.
		stored, storeErr := h.core.Store().KnowledgeStore().GetKnowledge(ctx, spaceID, args.ID)
		if storeErr != nil || stored == nil {
			return nil, UpdateKnowledgeOutput{}, errors.New("mcp.update_knowledge.get", i18n.ERROR_NOT_FOUND, storeErr).Code(http.StatusNotFound)
		}
		plain, decErr := h.core.DecryptData(stored.Content)
		if decErr != nil {
			return nil, UpdateKnowledgeOutput{}, errors.New("mcp.update_knowledge.decrypt", i18n.ERROR_INTERNAL, decErr)
		}
		if args.Content != string(plain) {
			updateArgs.Content = types.KnowledgeContent(args.Content)
			updateArgs.ContentType = types.KNOWLEDGE_CONTENT_TYPE_MARKDOWN
			contentChanged = true
			fields = append(fields, "content")
		}
	}
	if hasTitle {
		updateArgs.Title = args.Title
		fields = append(fields, "title")
	}
	if hasTags {
		updateArgs.Tags = append([]string(nil), args.Tags...)
		fields = append(fields, "tags")
	}
	if hasResource {
		updateArgs.Resource = args.Resource
		fields = append(fields, "resource")
	}
	if len(fields) == 0 {
		return nil, UpdateKnowledgeOutput{}, errors.New("mcp.update_knowledge.fields", i18n.ERROR_INVALIDARGUMENT, fmt.Errorf("at least one of content, title, tags, or resource is required")).Code(http.StatusBadRequest)
	}

	if err := logic.Update(spaceID, args.ID, updateArgs); err != nil {
		return nil, UpdateKnowledgeOutput{}, err
	}

	status := "updated"
	message := "Knowledge updated"
	if contentChanged {
		status = "updated_and_reprocessing"
		message = "Knowledge updated and content is being reprocessed"
	}
	output := UpdateKnowledgeOutput{
		ID:            args.ID,
		Status:        status,
		UpdatedFields: fields,
		Message:       message,
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: message},
		},
	}, output, nil
}

// RegisterUpdateKnowledgeTool registers update_knowledge.
func RegisterUpdateKnowledgeTool(server *mcp.Server, core *core.Core) {
	handler := NewUpdateKnowledgeHandler(core)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "update_knowledge",
		Description: "Update a knowledge entry you authored in the current space. At least one of content, title, tags, or resource is required. content is a full markdown replacement and is reprocessed; omit it to change metadata without clearing the body or re-running summarization. Content is limited to 500000 UTF-8 bytes before encryption and is rejected, not truncated. resource is a resource id. Omit it to leave the current binding unchanged, including a legacy id that is no longer stored. Pass knowledge for the virtual default category, which is not a stored row. A non-default id must already exist; if it does not, the call is rejected so you can list_resources or create_resource first. Rebinding to another existing id or back to knowledge is allowed. An omitted resource does not read X-Resource. resource __memory__ is not allowed. The response does not include the body; call get_knowledge for the full text and do not write a blocks preview back. Viewers can update their own entries. Editors cannot update another author's entry through this tool.",
	}, handler.Handle)
}

func requireMCPEditPermission(ctx context.Context, appCore *core.Core, userID, spaceID string) error {
	return requireMCPSpacePermission(ctx, appCore, userID, spaceID, srv.PermissionEdit)
}

func requireMCPViewPermission(ctx context.Context, appCore *core.Core, userID, spaceID string) error {
	return requireMCPSpacePermission(ctx, appCore, userID, spaceID, srv.PermissionView)
}

func requireMCPSpacePermission(ctx context.Context, appCore *core.Core, userID, spaceID, permission string) error {
	membership, err := appCore.Store().UserSpaceStore().GetUserSpaceRole(ctx, userID, spaceID)
	if err != nil || membership == nil || !appCore.Srv().RBAC().CheckPermission(membership.Role, permission) {
		return errors.New("mcp.create_knowledge.permission", i18n.ERROR_PERMISSION_DENIED, fmt.Errorf("permission denied: %s is required", permission)).Code(http.StatusForbidden)
	}
	return nil
}

func rejectOversizeKnowledgeContent(n int) error {
	if n > mcpKnowledgeContentByteLimit {
		return errors.New("mcp.knowledge.content_limit", i18n.ERROR_INVALIDARGUMENT, fmt.Errorf("content length %d exceeds the 500000 byte plaintext limit", n)).Code(http.StatusBadRequest)
	}
	return nil
}
