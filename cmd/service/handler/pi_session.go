package handler

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	v1 "github.com/quka-ai/quka-ai/app/logic/v1"
	"github.com/quka-ai/quka-ai/app/response"
	pkgerrors "github.com/quka-ai/quka-ai/pkg/errors"
	"github.com/quka-ai/quka-ai/pkg/i18n"
	"github.com/quka-ai/quka-ai/pkg/pi"
)

type createPiSessionResponse struct {
	PiSessionID string `json:"pi_session_id"`
}

type piPromptRequest struct {
	Message       string `json:"message"`
	SpaceID       string `json:"space_id"`
	Authorization string `json:"authorization"`
}

func (s *HttpSrv) CreatePiSession(c *gin.Context) {
	claims, ok := v1.InjectTokenClaim(c)
	if !ok || claims.GetUser() == "" {
		response.APIError(c, pkgerrors.New("api.CreatePiSession", i18n.ERROR_UNAUTHORIZED, nil).Code(http.StatusUnauthorized))
		return
	}
	// Body space_id is ignored. The path :spaceid is the session space.
	var body struct {
		SpaceID string `json:"space_id"`
	}
	if err := decodeJSON(c, &body); err != nil {
		response.APIError(c, pkgerrors.New("api.CreatePiSession.bind", i18n.ERROR_INVALIDARGUMENT, err).Code(http.StatusBadRequest))
		return
	}
	_ = body.SpaceID

	spaceID := c.Param("spaceid")
	id, err := pi.Start(pi.StartRequest{
		SpaceID:     spaceID,
		UserID:      claims.GetUser(),
		AccessToken: c.GetHeader("X-Access-Token"),
		BaseURL:     requestBaseURL(c),
		Publisher:   s.Core.Srv().Centrifuge(),
	})
	if err != nil {
		writePiError(c, "api.CreatePiSession", err)
		return
	}
	response.APISuccess(c, createPiSessionResponse{PiSessionID: id})
}

func (s *HttpSrv) PromptPiSession(c *gin.Context) {
	claims, ok := v1.InjectTokenClaim(c)
	if !ok || claims.GetUser() == "" {
		response.APIError(c, pkgerrors.New("api.PromptPiSession", i18n.ERROR_UNAUTHORIZED, nil).Code(http.StatusUnauthorized))
		return
	}
	var body piPromptRequest
	if err := decodeJSON(c, &body); err != nil {
		response.APIError(c, pkgerrors.New("api.PromptPiSession.bind", i18n.ERROR_INVALIDARGUMENT, err).Code(http.StatusBadRequest))
		return
	}
	if strings.TrimSpace(body.Message) == "" {
		response.APIError(c, pkgerrors.New("api.PromptPiSession.message", i18n.ERROR_INVALIDARGUMENT, nil).Code(http.StatusBadRequest))
		return
	}
	// Prompt text stays a prompt. space_id / authorization in the body are not
	// forwarded to the Pi process or to MCP.
	err := pi.Prompt(c.Param("spaceid"), c.Param("id"), claims.GetUser(), body.Message)
	if err != nil {
		writePiError(c, "api.PromptPiSession", err)
		return
	}
	response.APISuccess(c, createPiSessionResponse{PiSessionID: c.Param("id")})
}

func (s *HttpSrv) AbortPiSession(c *gin.Context) {
	claims, ok := v1.InjectTokenClaim(c)
	if !ok || claims.GetUser() == "" {
		response.APIError(c, pkgerrors.New("api.AbortPiSession", i18n.ERROR_UNAUTHORIZED, nil).Code(http.StatusUnauthorized))
		return
	}
	err := pi.Abort(c.Param("spaceid"), c.Param("id"), claims.GetUser())
	if err != nil {
		writePiError(c, "api.AbortPiSession", err)
		return
	}
	response.APISuccess(c, nil)
}

func writePiError(c *gin.Context, trace string, err error) {
	var rejected *pi.ToolRejectedError
	switch {
	case errors.As(err, &rejected):
		slog.Warn("pi tool self-check rejected session",
			slog.String("trace", trace),
			slog.Any("tools", rejected.Tools))
		response.APIError(c, pkgerrors.New(trace, i18n.ERROR_PI_TOOL_REJECTED, err).Code(http.StatusConflict))
	case errors.Is(err, pi.ErrNotFound):
		response.APIError(c, pkgerrors.New(trace, i18n.ERROR_NOT_FOUND, err).Code(http.StatusNotFound))
	case errors.Is(err, pi.ErrNotOwner):
		response.APIError(c, pkgerrors.New(trace, i18n.ERROR_PERMISSION_DENIED, err).Code(http.StatusForbidden))
	default:
		slog.Error("pi session request failed", slog.String("trace", trace), slog.String("error", err.Error()))
		response.APIError(c, pkgerrors.New(trace, i18n.ERROR_PI_UNAVAILABLE, err).Code(http.StatusBadGateway))
	}
}

func decodeJSON(c *gin.Context, dst any) error {
	if c.Request.Body == nil {
		return nil
	}
	err := json.NewDecoder(c.Request.Body).Decode(dst)
	if err == nil || errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

func requestBaseURL(c *gin.Context) string {
	scheme := "http"
	if c.Request.TLS != nil {
		scheme = "https"
	}
	if forwarded := strings.TrimSpace(c.GetHeader("X-Forwarded-Proto")); forwarded != "" {
		scheme = forwarded
	}
	host := c.Request.Host
	if host == "" {
		host = "127.0.0.1"
	}
	return scheme + "://" + host
}
