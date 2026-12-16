package tools

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/quka-ai/quka-ai/app/core"
	"github.com/quka-ai/quka-ai/pkg/mcp/auth"
	"github.com/quka-ai/quka-ai/pkg/mcp/redact"
)

const revealToolDescription = "When a Quka MCP read returned a redaction_session_id, call this tool once with that redaction_session_id and your full final_text before the user-visible answer. The server decides the reveal url by checking whether final_text contains a $hidden[ref:...] from that session. Do not decide from natural language, and do not try to restore hidden text."

// RequestSensitiveRevealInput is the agent request for a reveal link.
type RequestSensitiveRevealInput struct {
	RedactionSessionID string `json:"redaction_session_id,omitempty" jsonschema:"Session id returned by a redacted get_knowledge or search_knowledges call"`
	FinalText          string `json:"final_text,omitempty" jsonschema:"The full user-visible final answer. The server checks this text for $hidden[ref:...] from the session."`
}

// RequestSensitiveRevealOutput is the server decision. url is present only
// when status is reveal_available.
type RequestSensitiveRevealOutput struct {
	Status  string `json:"status" jsonschema:"reveal_available, no_hit, session_expired, forbidden, or invalid_argument"`
	URL     string `json:"url,omitempty" jsonschema:"Signed reveal url. Omitted unless status is reveal_available."`
	Message string `json:"message,omitempty" jsonschema:"Short explanation with no hidden plaintext"`
}

// RequestSensitiveRevealHandler decides whether the final text earns a reveal url.
type RequestSensitiveRevealHandler struct {
	core *core.Core
}

// NewRequestSensitiveRevealHandler creates the reveal handler.
func NewRequestSensitiveRevealHandler(core *core.Core) *RequestSensitiveRevealHandler {
	return &RequestSensitiveRevealHandler{core: core}
}

// Handle validates the arguments and lets the server decide the url.
func (h *RequestSensitiveRevealHandler) Handle(
	ctx context.Context,
	_ *mcp.CallToolRequest,
	args RequestSensitiveRevealInput,
) (*mcp.CallToolResult, RequestSensitiveRevealOutput, error) {
	userCtx, ok := auth.GetUserContext(ctx)
	if !ok {
		return nil, RequestSensitiveRevealOutput{}, fmt.Errorf("user context not found")
	}
	decision, err := redact.Decide(ctx, h.core, userCtx.User, userCtx.Field("space_id"), args.RedactionSessionID, args.FinalText)
	if err != nil {
		slog.Error("mcp request_sensitive_reveal failed", slog.String("reason", "store"))
		return nil, RequestSensitiveRevealOutput{}, redact.ErrStore
	}
	output := RequestSensitiveRevealOutput{
		Status:  decision.Status,
		URL:     decision.URL,
		Message: decision.Message,
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: decision.Message},
		},
	}, output, nil
}

// RegisterRequestSensitiveRevealTool registers request_sensitive_reveal.
func RegisterRequestSensitiveRevealTool(server *mcp.Server, core *core.Core) {
	handler := NewRequestSensitiveRevealHandler(core)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "request_sensitive_reveal",
		Description: revealToolDescription,
	}, handler.Handle)
}
