package centrifuge

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/quka-ai/quka-ai/app/store"
	"github.com/quka-ai/quka-ai/pkg/types"
)

// Pi session channels are a new prefix. OnSubscribe today falls through to the
// unknown-prefix branch, which only logs a warning and then allows the
// subscription. These tests lock the approved rule: /pi_session/{spaceID}/{piSessionID}
// is allowed only for the session owner who also has a role in that space.
// A channel with no recorded owner fails closed. Cross-user subscribe is denied.
// Denial uses centrifuge.ErrorPermissionDenied (code 103), same as chat sessions.

const (
	piSubscribeSpace = "space-pi"
	piSubscribeApp   = "default"
)

func TestPiSessionSubscribe_SpaceMemberWithoutOwnedSessionDenied(t *testing.T) {
	// user-member belongs to space-pi. There is no Pi session owned by them.
	// Space role alone must not be enough, and the prefix must not be allowed
	// just because it is unknown.
	result := subscribePi(t, "token-member", "/pi_session/"+piSubscribeSpace+"/sess-missing")
	if result.allowed {
		t.Fatalf("subscribe %s by space member user-member was allowed (frame %s). OnSubscribe must explicitly validate the /pi_session/ prefix: the subscriber has to be the channel owner AND have a role in that space. An unknown session fails closed. Do not use the unknown-prefix warn-and-allow branch", "/pi_session/"+piSubscribeSpace+"/sess-missing", result.raw)
	}
	if result.code != 103 {
		t.Fatalf("subscribe denial code = %d, want 103 centrifuge.ErrorPermissionDenied; frame %s", result.code, result.raw)
	}
}

func TestPiSessionSubscribe_OutsiderDenied(t *testing.T) {
	result := subscribePi(t, "token-outsider", "/pi_session/"+piSubscribeSpace+"/sess-missing")
	if result.allowed {
		t.Fatalf("subscribe %s by a user with no space role was allowed (frame %s). /pi_session/ must be rejected for non-members instead of the unknown-prefix warn-and-allow branch", "/pi_session/"+piSubscribeSpace+"/sess-missing", result.raw)
	}
	if result.code != 103 {
		t.Fatalf("outsider denial code = %d, want 103; frame %s", result.code, result.raw)
	}
}

func TestPiSessionSubscribe_IncompleteChannelDenied(t *testing.T) {
	for _, channel := range []string{
		"/pi_session/",
		"/pi_session/" + piSubscribeSpace,
		"/pi_session/" + piSubscribeSpace + "/",
	} {
		t.Run(channel, func(t *testing.T) {
			result := subscribePi(t, "token-member", channel)
			if result.allowed {
				t.Fatalf("subscribe %s was allowed (frame %s). A /pi_session/ channel without {spaceID}/{piSessionID} must be denied", channel, result.raw)
			}
			if result.code != 103 {
				t.Fatalf("incomplete channel %s denial code = %d, want 103; frame %s", channel, result.code, result.raw)
			}
		})
	}
}

func TestUnknownChannelPrefixRemainsWarnOnly(t *testing.T) {
	// Lock the existing branch for prefixes this change does not own.
	// /pi_session/ is the prefix that must leave that branch.
	result := subscribePi(t, "token-member", "/other/topic")
	if !result.allowed {
		t.Fatalf("subscribe /other/topic was rejected (frame %s). Only the new /pi_session/ prefix is required to grow an explicit check; unrelated prefixes keep the current unknown-prefix behavior", result.raw)
	}
}

type subscribeOutcome struct {
	allowed bool
	code    uint32
	raw     string
}

func subscribePi(t *testing.T, token, channel string) subscribeOutcome {
	t.Helper()
	mgr := newPiSubscribeManager(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/connection/websocket", func(w http.ResponseWriter, r *http.Request) {
		if err := mgr.HandleWebSocket(w, r); err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	dialer := websocket.Dialer{
		Subprotocols:     []string{"centrifuge-json"},
		HandshakeTimeout: 2 * time.Second,
	}
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/connection/websocket"
	conn, _, err := dialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial centrifuge websocket: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	client := &piWS{conn: conn, frames: make(chan []byte, 32)}
	go client.read()

	if err := conn.WriteJSON(map[string]any{
		"id": 1,
		"connect": map[string]any{
			"token": token,
			"name":  "pi-subscribe-test",
		},
	}); err != nil {
		t.Fatalf("write connect: %v", err)
	}
	connectFrame, err := client.waitID(1, 3*time.Second)
	if err != nil {
		t.Fatalf("connect did not complete (%v). frames: %s", err, client.dump())
	}
	if code := frameErrorCode(connectFrame); code != 0 {
		t.Fatalf("connect rejected with code %d frame %s", code, connectFrame)
	}

	if err := conn.WriteJSON(map[string]any{
		"id": 2,
		"subscribe": map[string]any{
			"channel": channel,
		},
	}); err != nil {
		t.Fatalf("write subscribe: %v", err)
	}
	frame, err := client.waitID(2, 3*time.Second)
	if err != nil {
		t.Fatalf("subscribe %s produced no reply (%v). frames: %s", channel, err, client.dump())
	}
	code := frameErrorCode(frame)
	return subscribeOutcome{allowed: code == 0 && strings.Contains(frame, `"subscribe"`), code: code, raw: frame}
}

func newPiSubscribeManager(t *testing.T) *Manager {
	t.Helper()
	exp := time.Now().Add(time.Hour).Unix()
	tokens := &piTokenStore{rows: map[string]*types.AccessToken{
		piSubscribeApp + "\x00token-member":   {Appid: piSubscribeApp, UserID: "user-member", Token: "token-member", ExpiresAt: exp},
		piSubscribeApp + "\x00token-outsider": {Appid: piSubscribeApp, UserID: "user-outsider", Token: "token-outsider", ExpiresAt: exp},
	}}
	users := &piUserStore{rows: map[string]*types.User{
		piSubscribeApp + "\x00user-member":   {ID: "user-member", Appid: piSubscribeApp},
		piSubscribeApp + "\x00user-outsider": {ID: "user-outsider", Appid: piSubscribeApp},
	}}
	spaces := &piSpaceStore{rows: map[string]*types.UserSpace{
		"user-member\x00" + piSubscribeSpace: {UserID: "user-member", SpaceID: piSubscribeSpace, Role: "role-member"},
	}}
	mgr, err := NewManager(DefaultConfig(), &piSubscribeAuthor{
		tokens: tokens,
		users:  users,
		spaces: spaces,
		chats:  piChatStore{},
	})
	if err != nil {
		t.Fatalf("new centrifuge manager: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = mgr.Shutdown(ctx)
	})
	return mgr
}

type piWS struct {
	conn   *websocket.Conn
	mu     sync.Mutex
	seen   []string
	frames chan []byte
}

func (c *piWS) read() {
	for {
		_, msg, err := c.conn.ReadMessage()
		if err != nil {
			close(c.frames)
			return
		}
		if len(msg) == 0 || string(msg) == "{}" {
			_ = c.conn.WriteMessage(websocket.TextMessage, []byte(`{}`))
			continue
		}
		raw := string(msg)
		c.mu.Lock()
		c.seen = append(c.seen, raw)
		c.mu.Unlock()
		c.frames <- msg
	}
}

func (c *piWS) dump() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Join(c.seen, "\n")
}

func (c *piWS) waitID(id int, d time.Duration) (string, error) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		select {
		case <-timer.C:
			return "", context.DeadlineExceeded
		case msg, ok := <-c.frames:
			if !ok {
				return "", context.Canceled
			}
			var probe struct {
				ID int `json:"id"`
			}
			if json.Unmarshal(msg, &probe) == nil && probe.ID == id {
				return string(msg), nil
			}
		}
	}
}

func frameErrorCode(frame string) uint32 {
	var probe struct {
		Error *struct {
			Code uint32 `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(frame), &probe) != nil || probe.Error == nil {
		return 0
	}
	return probe.Error.Code
}

type piSubscribeAuthor struct {
	tokens store.AccessTokenStore
	users  store.UserStore
	spaces store.UserSpaceStore
	chats  store.ChatSessionStore
}

func (a *piSubscribeAuthor) AccessTokenStore() store.AccessTokenStore { return a.tokens }
func (a *piSubscribeAuthor) UserStore() store.UserStore               { return a.users }
func (a *piSubscribeAuthor) UserSpaceStore() store.UserSpaceStore     { return a.spaces }
func (a *piSubscribeAuthor) ChatSessionStore() store.ChatSessionStore { return a.chats }
func (a *piSubscribeAuthor) Cache() types.Cache                       { return nil }

type piTokenStore struct {
	rows map[string]*types.AccessToken
}

func (s *piTokenStore) GetTable(...interface{}) string                  { return "token" }
func (s *piTokenStore) Create(context.Context, types.AccessToken) error { return nil }
func (s *piTokenStore) GetAccessToken(_ context.Context, appid, token string) (*types.AccessToken, error) {
	row := s.rows[appid+"\x00"+token]
	if row == nil {
		return nil, sql.ErrNoRows
	}
	cp := *row
	return &cp, nil
}
func (s *piTokenStore) Delete(context.Context, string, string, int64) error { return nil }
func (s *piTokenStore) Deletes(context.Context, string, string, []int64) error {
	return nil
}
func (s *piTokenStore) ListAccessTokens(context.Context, string, string, uint64, uint64) ([]types.AccessToken, error) {
	return nil, nil
}
func (s *piTokenStore) ClearUserTokens(context.Context, string, string) error { return nil }
func (s *piTokenStore) Total(context.Context, string, string) (int64, error)  { return 0, nil }

type piUserStore struct {
	rows map[string]*types.User
}

func (s *piUserStore) GetTable(...interface{}) string           { return "user" }
func (s *piUserStore) Create(context.Context, types.User) error { return nil }
func (s *piUserStore) GetUser(_ context.Context, appid, id string) (*types.User, error) {
	row := s.rows[appid+"\x00"+id]
	if row == nil {
		return nil, sql.ErrNoRows
	}
	cp := *row
	return &cp, nil
}
func (s *piUserStore) GetByEmail(context.Context, string, string) (*types.User, error) {
	return nil, sql.ErrNoRows
}
func (s *piUserStore) UpdateUserProfile(context.Context, string, string, string, string, string) error {
	return nil
}
func (s *piUserStore) UpdateUserPassword(context.Context, string, string, string, string) error {
	return nil
}
func (s *piUserStore) Delete(context.Context, string, string) error { return nil }
func (s *piUserStore) ListUsers(context.Context, types.ListUserOptions, uint64, uint64) ([]types.User, error) {
	return nil, nil
}
func (s *piUserStore) Total(context.Context, types.ListUserOptions) (int64, error) { return 0, nil }
func (s *piUserStore) ListUsersWithGlobalRole(context.Context, types.ListUserOptions, string, uint64, uint64) ([]types.UserWithRole, error) {
	return nil, nil
}
func (s *piUserStore) TotalWithGlobalRole(context.Context, types.ListUserOptions, string) (int64, error) {
	return 0, nil
}
func (s *piUserStore) UpdateUserPlan(context.Context, string, string, string) error { return nil }
func (s *piUserStore) BatchUpdateUserPlan(context.Context, string, []string, string) error {
	return nil
}

type piSpaceStore struct {
	rows map[string]*types.UserSpace
}

func (s *piSpaceStore) GetTable(...interface{}) string                { return "user_space" }
func (s *piSpaceStore) Create(context.Context, types.UserSpace) error { return nil }
func (s *piSpaceStore) GetUserSpaceRole(_ context.Context, userID, spaceID string) (*types.UserSpace, error) {
	row := s.rows[userID+"\x00"+spaceID]
	if row == nil {
		return nil, sql.ErrNoRows
	}
	cp := *row
	return &cp, nil
}
func (s *piSpaceStore) GetSpaceChief(context.Context, string) (*types.UserSpace, error) {
	return nil, sql.ErrNoRows
}
func (s *piSpaceStore) Update(context.Context, string, string, string) error { return nil }
func (s *piSpaceStore) List(context.Context, types.ListUserSpaceOptions, uint64, uint64) ([]types.UserSpace, error) {
	return nil, nil
}
func (s *piSpaceStore) Total(context.Context, types.ListUserSpaceOptions) (int64, error) {
	return 0, nil
}
func (s *piSpaceStore) Delete(context.Context, string, string) error { return nil }
func (s *piSpaceStore) DeleteAll(context.Context, string) error      { return nil }
func (s *piSpaceStore) ListSpaceUsers(context.Context, string) ([]string, error) {
	return nil, nil
}

type piChatStore struct{}

func (piChatStore) GetTable(...interface{}) string                  { return "chat_session" }
func (piChatStore) Create(context.Context, types.ChatSession) error { return nil }
func (piChatStore) UpdateSessionStatus(context.Context, string, types.ChatSessionStatus) error {
	return nil
}
func (piChatStore) UpdateSessionTitle(context.Context, string, string) error { return nil }
func (piChatStore) GetByUserID(context.Context, string) ([]*types.ChatSession, error) {
	return nil, nil
}
func (piChatStore) GetChatSession(context.Context, string, string) (*types.ChatSession, error) {
	return nil, sql.ErrNoRows
}
func (piChatStore) UpdateChatSessionLatestAccessTime(context.Context, string, string) error {
	return nil
}
func (piChatStore) Delete(context.Context, string, string) error { return nil }
func (piChatStore) DeleteAll(context.Context, string) error      { return nil }
func (piChatStore) List(context.Context, string, string, uint64, uint64) ([]types.ChatSession, error) {
	return nil, nil
}
func (piChatStore) ListBeforeTime(context.Context, time.Time, uint64, uint64) ([]types.ChatSession, error) {
	return nil, nil
}
func (piChatStore) Total(context.Context, string, string) (int64, error) { return 0, nil }
