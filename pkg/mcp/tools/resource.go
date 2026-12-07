package tools

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/quka-ai/quka-ai/app/core"
	v1 "github.com/quka-ai/quka-ai/app/logic/v1"
	"github.com/quka-ai/quka-ai/pkg/errors"
	"github.com/quka-ai/quka-ai/pkg/i18n"
	"github.com/quka-ai/quka-ai/pkg/mcp/auth"
	"github.com/quka-ai/quka-ai/pkg/types"
	"github.com/quka-ai/quka-ai/pkg/utils"
)

// ListResourcesInput has no fields. Space comes only from the auth context.
type ListResourcesInput struct{}

// ListResourcesOutput is the space resource list, including the virtual default.
type ListResourcesOutput struct {
	List []types.Resource `json:"list"`
}

// GetResourceInput identifies one stored resource.
type GetResourceInput struct {
	ID string `json:"id" jsonschema:"Resource id. The virtual default category knowledge is not stored and is not returned."`
}

// CreateResourceInput creates one resource. cycle is allowed here and forbidden on update.
type CreateResourceInput struct {
	ID          string `json:"id,omitempty" jsonschema:"Optional resource id. The ids knowledge and __memory__ are reserved."`
	Title       string `json:"title,omitempty" jsonschema:"Optional title. The title knowledge is reserved."`
	Description string `json:"description,omitempty" jsonschema:"Optional description."`
	Tag         string `json:"tag" jsonschema:"Required tag, for example resources."`
	Cycle       int    `json:"cycle,omitempty" jsonschema:"Optional expiry cycle in days. Allowed when creating. 0 means the resource does not expire."`
}

// CreateResourceOutput is the stored resource metadata. It has no knowledge body.
type CreateResourceOutput struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
	Tag         string `json:"tag"`
	Cycle       int    `json:"cycle"`
}

// UpdateResourceInput changes title, description, or tag. cycle is rejected.
type UpdateResourceInput struct {
	ID          string `json:"id" jsonschema:"Resource id to update."`
	Title       string `json:"title,omitempty" jsonschema:"Replacement title."`
	Description string `json:"description,omitempty" jsonschema:"Replacement description."`
	Tag         string `json:"tag,omitempty" jsonschema:"Replacement tag."`
	Cycle       *int   `json:"cycle,omitempty" jsonschema:"Not accepted. Passing cycle is an invalid argument. Update only title, description, and tag."`
}

// UpdateResourceOutput reports the stored metadata after a metadata-only update.
type UpdateResourceOutput struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
	Tag         string `json:"tag"`
	Cycle       int    `json:"cycle"`
}

// DeleteResourceInput identifies the resource category to delete.
type DeleteResourceInput struct {
	ID string `json:"id" jsonschema:"Resource id to delete. The virtual default category knowledge cannot be deleted."`
}

// DeleteResourceOutput reports the unbind. It does not include knowledge bodies.
type DeleteResourceOutput struct {
	ID           string `json:"id"`
	UnboundCount int    `json:"unbound_count"`
	Message      string `json:"message"`
}

// RegisterResourceTools registers resource list/get/create/update/delete.
func RegisterResourceTools(server *mcp.Server, core *core.Core) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_resources",
		Description: "List resource categories in the current space. The default category id knowledge is virtual, not stored, and not a row; list_resources includes it. get_resource does not return that virtual category. Space comes only from the authenticated context.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ ListResourcesInput) (*mcp.CallToolResult, ListResourcesOutput, error) {
		spaceID, err := resourceSpace(ctx, core, false)
		if err != nil {
			return nil, ListResourcesOutput{}, err
		}
		list, err := v1.NewResourceLogic(ctx, core).ListSpaceResources(spaceID)
		if err != nil {
			return nil, ListResourcesOutput{}, err
		}
		if list == nil {
			list = []types.Resource{}
		}
		output := ListResourcesOutput{List: list}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "Listed resources"}},
		}, output, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_resource",
		Description: "Get one stored resource by id in the current space. The default category id knowledge is virtual and not stored. get_resource does not return it and responds not found. Use list_resources to see that virtual default, or omit resource / pass knowledge on the knowledge tools. Space comes only from the authenticated context.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args GetResourceInput) (*mcp.CallToolResult, types.Resource, error) {
		spaceID, err := resourceSpace(ctx, core, false)
		if err != nil {
			return nil, types.Resource{}, err
		}
		if args.ID == "" {
			return nil, types.Resource{}, errors.New("mcp.get_resource.id", i18n.ERROR_INVALIDARGUMENT, fmt.Errorf("invalid argument: resource id is required")).Code(http.StatusBadRequest)
		}
		if reservedResourceID(args.ID) {
			return nil, types.Resource{}, resourceNotAllowed()
		}
		data, err := v1.NewResourceLogic(ctx, core).GetResource(spaceID, args.ID)
		if err != nil {
			return nil, types.Resource{}, err
		}
		if data == nil {
			return nil, types.Resource{}, resourceNotFound()
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "Resource " + data.ID}},
		}, *data, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "create_resource",
		Description: "Create a resource category in the current space. tag is required. id, title, description, and cycle are optional. cycle may be set at creation. The id or title knowledge is reserved, and __memory__ is not allowed. Space comes only from the authenticated context.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args CreateResourceInput) (*mcp.CallToolResult, CreateResourceOutput, error) {
		userCtx, ok := auth.GetUserContext(ctx)
		if !ok {
			return nil, CreateResourceOutput{}, fmt.Errorf("user context not found")
		}
		spaceID := userCtx.Field("space_id")
		if err := requireMCPEditPermission(ctx, core, userCtx.User, spaceID); err != nil {
			return nil, CreateResourceOutput{}, err
		}
		if args.Tag == "" {
			return nil, CreateResourceOutput{}, errors.New("mcp.create_resource.tag", i18n.ERROR_INVALIDARGUMENT, fmt.Errorf("invalid argument: tag is required")).Code(http.StatusBadRequest)
		}
		if args.ID == "" {
			args.ID = utils.GenRandomID()
		}
		if err := v1.NewResourceLogic(ctx, core).CreateResource(spaceID, userCtx.User, args.ID, args.Title, args.Description, args.Tag, args.Cycle); err != nil {
			return nil, CreateResourceOutput{}, err
		}
		title := args.Title
		if title == "" {
			title = args.ID
		}
		output := CreateResourceOutput{
			ID:          args.ID,
			Title:       title,
			Description: args.Description,
			Tag:         args.Tag,
			Cycle:       args.Cycle,
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "Resource created: " + output.ID}},
		}, output, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "update_resource",
		Description: "Update a stored resource's title, description, or tag. Passing cycle is an invalid argument and is not applied. The virtual default category knowledge is not stored and cannot be updated. __memory__ is not allowed. Space comes only from the authenticated context.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args UpdateResourceInput) (*mcp.CallToolResult, UpdateResourceOutput, error) {
		spaceID, err := resourceSpace(ctx, core, true)
		if err != nil {
			return nil, UpdateResourceOutput{}, err
		}
		if args.ID == "" {
			return nil, UpdateResourceOutput{}, errors.New("mcp.update_resource.id", i18n.ERROR_INVALIDARGUMENT, fmt.Errorf("invalid argument: resource id is required")).Code(http.StatusBadRequest)
		}
		if args.Cycle != nil {
			return nil, UpdateResourceOutput{}, errors.New("mcp.update_resource.cycle", i18n.ERROR_INVALIDARGUMENT, fmt.Errorf("invalid argument: cycle cannot be changed")).Code(http.StatusBadRequest)
		}
		if reservedResourceID(args.ID) {
			return nil, UpdateResourceOutput{}, resourceNotAllowed()
		}
		current, err := v1.NewResourceLogic(ctx, core).GetResource(spaceID, args.ID)
		if err != nil {
			return nil, UpdateResourceOutput{}, err
		}
		if current == nil {
			return nil, UpdateResourceOutput{}, resourceNotFound()
		}
		title := current.Title
		if args.Title != "" {
			title = args.Title
		}
		description := current.Description
		if args.Description != "" {
			description = args.Description
		}
		tag := current.Tag
		if args.Tag != "" {
			tag = args.Tag
		}
		// Keep the stored cycle so this path does not batch-rewrite expired_at.
		if err := v1.NewResourceLogic(ctx, core).Update(spaceID, args.ID, title, description, tag, current.Cycle); err != nil {
			return nil, UpdateResourceOutput{}, err
		}
		output := UpdateResourceOutput{
			ID:          args.ID,
			Title:       title,
			Description: description,
			Tag:         tag,
			Cycle:       current.Cycle,
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "Resource updated: " + args.ID}},
		}, output, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "delete_resource",
		Description: "Delete a stored resource category. Knowledge under it is unbound to the default category knowledge and kept. The virtual default category knowledge cannot be deleted. __memory__ is not allowed. The response does not include knowledge bodies. Space comes only from the authenticated context.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args DeleteResourceInput) (*mcp.CallToolResult, DeleteResourceOutput, error) {
		spaceID, err := resourceSpace(ctx, core, true)
		if err != nil {
			return nil, DeleteResourceOutput{}, err
		}
		if args.ID == "" {
			return nil, DeleteResourceOutput{}, errors.New("mcp.delete_resource.id", i18n.ERROR_INVALIDARGUMENT, fmt.Errorf("invalid argument: resource id is required")).Code(http.StatusBadRequest)
		}
		unbound, err := countResourceKnowledge(ctx, core, spaceID, args.ID)
		if err != nil {
			return nil, DeleteResourceOutput{}, err
		}
		if err := v1.NewResourceLogic(ctx, core).Delete(spaceID, args.ID); err != nil {
			return nil, DeleteResourceOutput{}, err
		}
		output := DeleteResourceOutput{
			ID:           args.ID,
			UnboundCount: unbound,
			Message:      "Resource deleted. Knowledge now uses the default category.",
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: output.Message}},
		}, output, nil
	})
}

func resourceSpace(ctx context.Context, appCore *core.Core, edit bool) (string, error) {
	userCtx, ok := auth.GetUserContext(ctx)
	if !ok {
		return "", fmt.Errorf("user context not found")
	}
	spaceID := userCtx.Field("space_id")
	var err error
	if edit {
		err = requireMCPEditPermission(ctx, appCore, userCtx.User, spaceID)
	} else {
		err = requireMCPViewPermission(ctx, appCore, userCtx.User, spaceID)
	}
	if err != nil {
		return "", err
	}
	return spaceID, nil
}

func reservedResourceID(id string) bool {
	return id == types.DEFAULT_RESOURCE || id == types.MEMORY_BACKING_RESOURCE
}

func resourceNotFound() error {
	return errors.New("mcp.resource.not_found", i18n.ERROR_NOT_FOUND, fmt.Errorf("resource not found")).Code(http.StatusNotFound)
}

func resourceNotAllowed() error {
	return errors.New("mcp.resource.not_allowed", i18n.ERROR_NOT_FOUND, fmt.Errorf("resource is not allowed")).Code(http.StatusNotFound)
}

func countResourceKnowledge(ctx context.Context, appCore *core.Core, spaceID, resourceID string) (int, error) {
	if reservedResourceID(resourceID) {
		return 0, nil
	}
	ids, err := appCore.Store().KnowledgeStore().ListKnowledgeIDs(ctx, types.GetKnowledgeOptions{
		SpaceID: spaceID,
		Resource: &types.ResourceQuery{
			Include: []string{resourceID},
		},
		IncludeExpired: true,
	}, types.NO_PAGINATION, types.NO_PAGINATION)
	if err != nil && err != sql.ErrNoRows {
		return 0, errors.New("mcp.delete_resource.count", i18n.ERROR_INTERNAL, err)
	}
	return len(ids), nil
}
