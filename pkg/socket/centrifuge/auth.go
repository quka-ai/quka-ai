package centrifuge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/centrifugal/centrifuge"

	"github.com/quka-ai/quka-ai/app/store"
	"github.com/quka-ai/quka-ai/pkg/auth"
	"github.com/quka-ai/quka-ai/pkg/pi"
	"github.com/quka-ai/quka-ai/pkg/types"
	"github.com/quka-ai/quka-ai/pkg/types/protocol"
	"github.com/quka-ai/quka-ai/pkg/utils"
)

type Author interface {
	AccessTokenStore() store.AccessTokenStore
	UserStore() store.UserStore
	UserSpaceStore() store.UserSpaceStore
	ChatSessionStore() store.ChatSessionStore
	Cache() types.Cache
}

// SimpleAuthHandler 临时简化的JWT认证处理器
// 注意：这是临时方案，用于解决当前认证问题
type SimpleAuthHandler struct {
	Store Author
}

// NewSimpleJWTAuthHandler 创建简化的JWT认证处理器
func NewSimpleJWTAuthHandler(store Author) *SimpleAuthHandler {
	return &SimpleAuthHandler{
		Store: store,
	}
}

// OnConnecting 处理连接认证 - 支持 auth token 和 access token 验证
func (a *SimpleAuthHandler) OnConnecting(ctx context.Context, event centrifuge.ConnectEvent) (centrifuge.ConnectReply, error) {
	slog.Info("WebSocket connection attempt",
		slog.String("token", utils.MaskString(event.Token, 6, 4)),
		slog.Any("headers", event.Headers))

	if event.Headers["x-auth-type"] == "" && len(event.Data) > 0 {
		slog.Debug("None headers in websocket connection request", slog.String("data", string(event.Data)))
		var connectData struct {
			AppID    string `json:"x-appid"`
			AuthType string `json:"x-auth-type"`
		}
		if err := json.Unmarshal(event.Data, &connectData); err != nil {
			slog.Debug("Failed to unmarshal connection data", slog.String("error", err.Error()), slog.String("data", string(event.Data)))
			return centrifuge.ConnectReply{}, err
		}

		if event.Headers == nil {
			event.Headers = make(map[string]string)
		}

		event.Headers["x-appid"] = connectData.AppID
		event.Headers["x-auth-type"] = connectData.AuthType

		slog.Debug("Parsed connection data from payload",
			slog.String("appid", connectData.AppID),
			slog.String("auth_type", connectData.AuthType))
	}

	if event.Headers["x-auth-type"] == "authorization" {
		// 首先尝试从缓存中验证 auth token
		tokenMeta, err := auth.ValidateTokenFromCache(ctx, event.Token, a.Store.Cache())
		if err != nil {
			slog.Debug("Auth token validation failed", slog.String("error", err.Error()))
			return centrifuge.ConnectReply{}, err
		}

		// auth token 验证成功，获取用户信息
		user, err := a.Store.UserStore().GetUser(ctx, tokenMeta.Appid, tokenMeta.UserID)
		if err != nil {
			slog.Error("Failed to get user from auth token", slog.String("error", err.Error()))
			return centrifuge.ConnectReply{}, err
		}

		return centrifuge.ConnectReply{
			Credentials: &centrifuge.Credentials{
				UserID: user.ID,
				Info:   []byte(`{"user_id":"` + user.ID + `"}`),
			},
		}, nil
	}

	// 如果 auth token 验证失败，尝试 access token
	appid := event.Headers["x-appid"]
	if appid == "" {
		appid = "default" // 使用默认 appid
	}

	token, err := a.Store.AccessTokenStore().GetAccessToken(ctx, appid, event.Token)
	if err != nil && err != sql.ErrNoRows {
		slog.Error("Failed to get access token", slog.String("error", err.Error()))
		return centrifuge.ConnectReply{}, err
	}

	if token == nil || token.ExpiresAt < time.Now().Unix() {
		slog.Warn("Access token is nil or expired")
		return centrifuge.ConnectReply{}, errors.New("access token is invalid or expired")
	}

	user, err := a.Store.UserStore().GetUser(ctx, token.Appid, token.UserID)
	if err != nil {
		slog.Error("Failed to get user from access token", slog.String("error", err.Error()))
		return centrifuge.ConnectReply{}, err
	}

	return centrifuge.ConnectReply{
		Credentials: &centrifuge.Credentials{
			UserID: user.ID,
			Info:   []byte(`{"user_id":"` + user.ID + `"}`),
		},
	}, nil
}

// OnSubscribe 处理频道订阅权限验证 - 临时允许所有订阅
func (a *SimpleAuthHandler) OnSubscribe(ctx context.Context, client *centrifuge.Client, event centrifuge.SubscribeEvent) (centrifuge.SubscribeReply, error) {
	userID := client.UserID()
	channel := event.Channel

	slog.Debug("user subscribing to channel",
		slog.String("user_id", userID),
		slog.String("channel", channel))

	switch true {
	case strings.Contains(channel, protocol.UserTopicPrefix):
		userID := strings.TrimPrefix(channel, protocol.UserTopicPrefix)
		if userID != client.UserID() {
			return centrifuge.SubscribeReply{}, centrifuge.ErrorPermissionDenied
		}
	case strings.Contains(channel, protocol.KnowledgeListTopicPrefix):
		spaceID := strings.TrimPrefix(channel, protocol.KnowledgeListTopicPrefix)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second*5)
		defer cancel()
		_, err := a.Store.UserSpaceStore().GetUserSpaceRole(ctx, userID, spaceID)
		if err != nil && err != sql.ErrNoRows {
			return centrifuge.SubscribeReply{}, err
		}
		if err == sql.ErrNoRows {
			return centrifuge.SubscribeReply{}, centrifuge.ErrorPermissionDenied
		}
	case strings.Contains(channel, protocol.ChatSessionIMTopicPrefix):
		sessionInfo := strings.Split(channel, "/")
		if len(sessionInfo) < 4 {
			return centrifuge.SubscribeReply{}, centrifuge.ErrorPermissionDenied
		}

		ctx, cancel := context.WithTimeout(context.Background(), time.Second*5)
		defer cancel()

		session, err := a.Store.ChatSessionStore().GetChatSession(ctx, sessionInfo[2], sessionInfo[3])
		if err != nil && err != sql.ErrNoRows {
			return centrifuge.SubscribeReply{}, err
		}
		if session == nil || session.UserID != userID {
			return centrifuge.SubscribeReply{}, centrifuge.ErrorPermissionDenied
		}
	case strings.HasPrefix(channel, protocol.PiSessionTopicPrefix):
		// /pi_session/{spaceID}/{piSessionID} is explicit. Do not fall through
		// to the unknown-prefix branch, which only warns and then allows.
		return a.authorizePiSession(userID, channel)
	default:
		slog.Warn("Unknown channel prefix, please add permission check", slog.String("channel", channel))
	}

	// 临时方案：允许所有订阅
	// TODO: 实现真正的权限验证
	return centrifuge.SubscribeReply{}, nil
}

// authorizePiSession allows /pi_session/{spaceID}/{piSessionID} only for the
// session owner who still has a role in that space. Unknown and incomplete
// channels are denied with centrifuge.ErrorPermissionDenied (103).
func (a *SimpleAuthHandler) authorizePiSession(userID, channel string) (centrifuge.SubscribeReply, error) {
	spaceID, sessionID, ok := protocol.ParsePiSessionChannel(channel)
	if !ok {
		slog.Warn("pi session subscribe denied",
			slog.String("user_id", userID),
			slog.String("channel", channel),
			slog.String("reason", "incomplete"))
		return centrifuge.SubscribeReply{}, centrifuge.ErrorPermissionDenied
	}
	owner, found := pi.LookupOwner(spaceID, sessionID)
	if !found || owner != userID {
		slog.Warn("pi session subscribe denied",
			slog.String("user_id", userID),
			slog.String("channel", channel),
			slog.String("reason", "not owner"))
		return centrifuge.SubscribeReply{}, centrifuge.ErrorPermissionDenied
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second*5)
	defer cancel()
	role, err := a.Store.UserSpaceStore().GetUserSpaceRole(ctx, userID, spaceID)
	if err != nil && err != sql.ErrNoRows {
		return centrifuge.SubscribeReply{}, err
	}
	if role == nil {
		slog.Warn("pi session subscribe denied",
			slog.String("user_id", userID),
			slog.String("channel", channel),
			slog.String("reason", "no space role"))
		return centrifuge.SubscribeReply{}, centrifuge.ErrorPermissionDenied
	}
	return centrifuge.SubscribeReply{}, nil
}
