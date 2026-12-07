package auth

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/quka-ai/quka-ai/app/core"
	v1 "github.com/quka-ai/quka-ai/app/logic/v1"
	"github.com/quka-ai/quka-ai/pkg/security"
)

// SetUserContext 将用户上下文设置到 context 中
func SetUserContext(ctx context.Context, userCtx *UserContext) context.Context {
	if userCtx.ExpiredAt == 0 {
		userCtx.ExpiredAt = time.Now().Add(30 * 24 * time.Hour).Unix() // 默认30天过期
	}
	claims := security.NewTokenClaims(userCtx.Appid, userCtx.Appid, userCtx.UserID, userCtx.PlanID, "", userCtx.ExpiredAt)
	claims.Fields["space_id"] = userCtx.SpaceID
	claims.Fields["resource"] = userCtx.Resource
	return context.WithValue(ctx, v1.TOKEN_CONTEXT_KEY, claims)
}

func GetUserContext(ctx context.Context) (security.TokenClaims, bool) {
	return v1.InjectTokenClaim(ctx)
}

// UserContext MCP 用户上下文
type UserContext struct {
	UserID    string
	Appid     string
	SpaceID   string
	Resource  string
	PlanID    string
	ExpiredAt int64
}

// ValidateRequest 验证 MCP 请求的认证信息。
// Access Token 只从 Authorization Header 读取（Bearer 或 raw token）。
// 查询参数 ?token= 已废除，带上也会被忽略，不能单独完成认证。
// space_id / resource 不是密钥，仍可来自 Header（X-Space-ID、X-Resource）或 query。
// 环境变量不参与认证。
func ValidateRequest(c *gin.Context, core *core.Core) (*UserContext, error) {
	var token, spaceID, resource string

	authHeader := c.GetHeader("Authorization")
	if authHeader != "" {
		parts := strings.SplitN(authHeader, " ", 2)
		if len(parts) == 2 && parts[0] == "Bearer" {
			token = strings.TrimSpace(parts[1])
		} else {
			token = strings.TrimSpace(parts[0])
		}
	}

	spaceID = c.Query("space_id")
	if spaceID == "" {
		spaceID = c.GetHeader("X-Space-ID")
	}

	resource = c.Query("resource")
	if resource == "" {
		resource = c.GetHeader("X-Resource")
	}

	// 验证必需参数
	if token == "" {
		return nil, fmt.Errorf("missing access token (provide via Authorization header)")
	}
	if spaceID == "" {
		return nil, fmt.Errorf("missing space_id (provide via URL param or X-Space-ID header)")
	}
	if resource == "" {
		resource = "knowledge" // 默认值
	}

	// 验证 token
	appid := core.DefaultAppid()
	ctx := c

	authLogic := v1.NewAuthLogic(ctx, core)
	accessToken, err := authLogic.GetAccessTokenDetail(appid, token)
	if err != nil {
		return nil, fmt.Errorf("invalid access token: %w", err)
	}

	// 检查 accessToken 是否为 nil (可能是 sql.ErrNoRows 被忽略的情况)
	if accessToken == nil {
		return nil, fmt.Errorf("access token not found")
	}

	// 检查过期
	if accessToken.ExpiresAt > 0 && accessToken.ExpiresAt < time.Now().Unix() {
		return nil, fmt.Errorf("access token expired")
	}

	// get user plan
	user, err := core.Store().UserStore().GetUser(ctx, accessToken.Appid, accessToken.UserID)
	if err != nil && err != sql.ErrNoRows {
		return nil, fmt.Errorf("failed to get user detail: %w", err)
	}

	if user == nil {
		return nil, fmt.Errorf("user not found")
	}

	hasAccess, err := core.Store().UserSpaceStore().GetUserSpaceRole(ctx, accessToken.UserID, spaceID)
	if err != nil || hasAccess == nil {
		return nil, fmt.Errorf("user does not have access to this space")
	}

	return &UserContext{
		UserID:    accessToken.UserID,
		Appid:     accessToken.Appid,
		SpaceID:   spaceID,
		Resource:  resource,
		PlanID:    user.PlanID,
		ExpiredAt: accessToken.ExpiresAt,
	}, nil
}
