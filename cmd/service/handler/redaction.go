package handler

import (
	"database/sql"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/quka-ai/quka-ai/app/core/srv"
	v1 "github.com/quka-ai/quka-ai/app/logic/v1"
	"github.com/quka-ai/quka-ai/app/response"
	"github.com/quka-ai/quka-ai/cmd/service/middleware"
	"github.com/quka-ai/quka-ai/pkg/errors"
	"github.com/quka-ai/quka-ai/pkg/i18n"
	"github.com/quka-ai/quka-ai/pkg/mcp/redact"
)

// RevealRedaction serves GET /api/v1/redaction/reveal/:token.
// A signed EncryptData token plus a logged-in user with PermissionView may
// read the hidden plaintext. A bare redaction session id is not a token.
func (s *HttpSrv) RevealRedaction(c *gin.Context) {
	raw := c.Param("token")
	if redact.IsBareSessionCredential(raw) {
		response.APIError(c, errors.New("redaction.reveal.session", i18n.ERROR_NOT_FOUND, nil).Code(http.StatusNotFound))
		return
	}

	// Same order as middleware.Authorization: X-Access-Token first, then
	// X-Authorization. A present but invalid X-Access-Token is returned as
	// an error and does not fall back. Cookie and query token are not read.
	accessToken := c.GetHeader(middleware.ACCESS_TOKEN_HEADER_KEY)
	matched, err := middleware.ParseAccessToken(c, accessToken, s.Core)
	if err != nil {
		response.APIError(c, err)
		return
	}
	if !matched {
		authToken := c.GetHeader(middleware.AUTH_TOKEN_HEADER_KEY)
		matched, err = middleware.ParseAuthToken(c, authToken, s.Core)
		if err != nil {
			response.APIError(c, err)
			return
		}
	}
	if !matched {
		response.APIError(c, errors.New("redaction.reveal.unauthorized", i18n.ERROR_UNAUTHORIZED, nil).Code(http.StatusUnauthorized))
		return
	}
	claims, ok := v1.InjectTokenClaim(c)
	if !ok || claims.User == "" {
		response.APIError(c, errors.New("redaction.reveal.unauthorized", i18n.ERROR_UNAUTHORIZED, nil).Code(http.StatusUnauthorized))
		return
	}

	tokenUser, spaceID, sessionID, exp, openErr := redact.OpenRevealToken(s.Core, raw)
	if openErr != nil {
		response.APIError(c, errors.New("redaction.reveal.token", i18n.ERROR_PERMISSION_DENIED, nil).Code(http.StatusForbidden))
		return
	}
	if tokenUser != claims.User {
		response.APIError(c, errors.New("redaction.reveal.user", i18n.ERROR_PERMISSION_DENIED, nil).Code(http.StatusForbidden))
		return
	}
	if time.Now().Unix() > exp {
		response.APIError(c, errors.New("redaction.reveal.expired", i18n.ERROR_PERMISSION_DENIED, nil).Code(http.StatusForbidden))
		return
	}
	membership, memberErr := s.Core.Store().UserSpaceStore().GetUserSpaceRole(c, claims.User, spaceID)
	if memberErr != nil && memberErr != sql.ErrNoRows {
		response.APIError(c, errors.New("redaction.reveal.role", i18n.ERROR_INTERNAL, nil).Code(http.StatusInternalServerError))
		return
	}
	if membership == nil || !s.Core.Srv().RBAC().CheckPermission(membership.Role, srv.PermissionView) {
		response.APIError(c, errors.New("redaction.reveal.permission", i18n.ERROR_PERMISSION_DENIED, nil).Code(http.StatusForbidden))
		return
	}

	content, loadErr := redact.Plaintext(c, s.Core, sessionID)
	if loadErr != nil || content == "" {
		response.APIError(c, errors.New("redaction.reveal.mapping", i18n.ERROR_PERMISSION_DENIED, nil).Code(http.StatusForbidden))
		return
	}
	response.APISuccess(c, gin.H{"content": content})
}
