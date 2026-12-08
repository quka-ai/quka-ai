package pi

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quka-ai/quka-ai/pkg/types"
	"github.com/quka-ai/quka-ai/pkg/types/protocol"
	"github.com/quka-ai/quka-ai/pkg/utils"
)

const (
	idleTimeout   = 15 * time.Minute
	stateTimeout  = 5 * time.Second
	piModelID     = "quka-hermes"
	piProviderID  = "quka"
	mcpServerName = "quka"
)

var (
	// ErrNotFound is returned when the path session is not in this process.
	ErrNotFound = errors.New("pi session not found")
	// ErrNotOwner is returned when the caller is not the session owner.
	ErrNotOwner = errors.New("pi session not owned by caller")
	// ErrUnavailable means the process cannot accept another prompt.
	ErrUnavailable = errors.New("pi session unavailable")
)

// ToolRejectedError means get_state advertised a tool outside the MVP allowlist.
// The session is not registered and cannot be prompted.
type ToolRejectedError struct {
	Tools []string
}

func (e *ToolRejectedError) Error() string {
	return "pi tools outside allowlist: " + strings.Join(e.Tools, ",")
}

// Publisher is the Centrifuge downlink. The host pushes assistant and tool
// events; it does not accept prompts on the socket.
type Publisher interface {
	PublishStreamMessage(topic string, eventType types.WsEventType, data interface{}) error
}

// StartRequest is the user and space bound into the child process.
// Credentials come from the create call, never from a later prompt body.
type StartRequest struct {
	SpaceID     string
	UserID      string
	AccessToken string
	// BaseURL is this server's origin, for example http://127.0.0.1:1234.
	// MCP and the LLM gateway are reached on that origin.
	BaseURL   string
	Publisher Publisher
}

var (
	regMu    sync.RWMutex
	registry = map[string]*Session{}
	cmdSeq   atomic.Uint64
)

func sessionKey(spaceID, sessionID string) string {
	return spaceID + "\x00" + sessionID
}

// LookupOwner returns the user that created the Pi session.
// An unknown session is not owned by anyone; callers must fail closed.
func LookupOwner(spaceID, sessionID string) (string, bool) {
	regMu.RLock()
	sess, ok := registry[sessionKey(spaceID, sessionID)]
	regMu.RUnlock()
	if !ok || sess == nil {
		return "", false
	}
	return sess.userID, true
}

func register(sess *Session) {
	regMu.Lock()
	registry[sessionKey(sess.spaceID, sess.id)] = sess
	regMu.Unlock()
}

func unregister(sess *Session) {
	regMu.Lock()
	if cur, ok := registry[sessionKey(sess.spaceID, sess.id)]; ok && cur == sess {
		delete(registry, sessionKey(sess.spaceID, sess.id))
	}
	regMu.Unlock()
}

func lookup(spaceID, sessionID string) (*Session, bool) {
	regMu.RLock()
	sess, ok := registry[sessionKey(spaceID, sessionID)]
	regMu.RUnlock()
	return sess, ok
}

// Start launches `pi` from PATH, checks the advertised tool list, and
// registers the session only when every tool is on the MVP allowlist.
func Start(req StartRequest) (string, error) {
	if req.Publisher == nil {
		return "", fmt.Errorf("%w: centrifuge publisher is nil", ErrUnavailable)
	}
	if strings.TrimSpace(req.SpaceID) == "" || strings.TrimSpace(req.UserID) == "" {
		return "", fmt.Errorf("%w: space and user are required", ErrUnavailable)
	}
	id := "pi_" + utils.GenRandomID()
	sess, err := newSession(req, id)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), stateTimeout)
	defer cancel()
	raw, err := sess.call(ctx, map[string]any{"id": nextCommandID(), "type": "get_state"})
	if err != nil {
		sess.shutdown()
		sess.waitExit()
		return "", fmt.Errorf("%w: get_state: %s", ErrUnavailable, err.Error())
	}
	present, names, err := toolsFromState(raw)
	if err != nil {
		sess.shutdown()
		sess.waitExit()
		return "", fmt.Errorf("%w: get_state: %s", ErrUnavailable, err.Error())
	}
	if present {
		if bad := disallowedTools(names); len(bad) > 0 {
			slog.Warn("pi session refused by tool self-check",
				slog.String("session_id", id),
				slog.String("space_id", req.SpaceID),
				slog.String("user_id", req.UserID),
				slog.Any("tools", bad))
			sess.shutdown()
			sess.waitExit()
			return "", &ToolRejectedError{Tools: bad}
		}
	}
	register(sess)
	sess.touch()
	slog.Info("pi session ready",
		slog.String("session_id", id),
		slog.String("space_id", req.SpaceID),
		slog.String("user_id", req.UserID),
		slog.String("channel", sess.topic))
	return id, nil
}

// Prompt sends one user message to the session owner's Pi process.
// The text is always a prompt command. It is never rewritten into RPC bash.
func Prompt(spaceID, sessionID, userID, message string) error {
	sess, ok := lookup(spaceID, sessionID)
	if !ok {
		return ErrNotFound
	}
	if sess.userID != userID {
		return ErrNotOwner
	}
	if sess.closed.Load() || sess.policyFailed.Load() {
		return ErrUnavailable
	}
	sess.touch()
	return sess.writeJSON(map[string]any{
		"id":      nextCommandID(),
		"type":    "prompt",
		"message": message,
	})
}

// Abort asks the Pi process to stop the current run. It does not call
// ChatLogic.StopStream and it does not send abort_bash.
func Abort(spaceID, sessionID, userID string) error {
	sess, ok := lookup(spaceID, sessionID)
	if !ok {
		return ErrNotFound
	}
	if sess.userID != userID {
		return ErrNotOwner
	}
	sess.userAborted.Store(true)
	return sess.writeJSON(map[string]any{
		"id":   nextCommandID(),
		"type": "abort",
	})
}

func nextCommandID() string {
	return fmt.Sprintf("cmd-%d", cmdSeq.Add(1))
}

// Session is one `pi --mode rpc` child bound to a user and a space.
type Session struct {
	id           string
	spaceID      string
	userID       string
	topic        string
	pub          Publisher
	rootDir      string
	workDir      string
	cmd          *exec.Cmd
	stdin        io.WriteCloser
	stdinBuf     *bufio.Writer
	writeMu      sync.Mutex
	pendingMu    sync.Mutex
	pending      map[string]chan []byte
	exited       chan struct{}
	userAborted  atomic.Bool
	policyFailed atomic.Bool
	closed       atomic.Bool
	failOnce     sync.Once
	doneOnce     sync.Once
	finishOnce   sync.Once
	timerMu      sync.Mutex
	idle         *time.Timer
}

func newSession(req StartRequest, id string) (*Session, error) {
	parent, err := os.MkdirTemp("", "quka-pi-"+id+"-")
	if err != nil {
		return nil, err
	}
	homeDir := filepath.Join(parent, "home")
	workDir := filepath.Join(parent, "work")
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		os.RemoveAll(parent)
		return nil, err
	}
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		os.RemoveAll(parent)
		return nil, err
	}
	base := strings.TrimRight(req.BaseURL, "/")
	mcpURL := base + "/api/v1/mcp"
	llmURL := base + "/api/v1/llm-gateway/v1"
	if err := writePiHome(homeDir, mcpURL, llmURL); err != nil {
		os.RemoveAll(parent)
		return nil, err
	}

	cmd := exec.Command("pi",
		"--mode", "rpc",
		"--no-session",
		"--no-builtin-tools",
		"--exclude-tools", strings.Join(excludedTools, ","),
		"--tools", "mcp__quka__*",
		"--provider", piProviderID,
		"--model", piModelID,
	)
	cmd.Dir = workDir
	cmd.Env = mergeEnv(map[string]string{
		"HOME":                   homeDir,
		"QUKA_MCP_URL":           mcpURL,
		"QUKA_MCP_AUTHORIZATION": req.AccessToken,
		"QUKA_MCP_SPACE_ID":      req.SpaceID,
		"QUKA_LLM_BASE_URL":      llmURL,
		"QUKA_LLM_API_KEY":       req.AccessToken,
		"OPENAI_BASE_URL":        llmURL,
		"OPENAI_API_KEY":         req.AccessToken,
	})
	stdin, err := cmd.StdinPipe()
	if err != nil {
		os.RemoveAll(parent)
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		os.RemoveAll(parent)
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		os.RemoveAll(parent)
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		os.RemoveAll(parent)
		return nil, fmt.Errorf("%w: start pi: %s", ErrUnavailable, err.Error())
	}

	sess := &Session{
		id:       id,
		spaceID:  req.SpaceID,
		userID:   req.UserID,
		topic:    protocol.PiSessionTopic(req.SpaceID, id),
		pub:      req.Publisher,
		rootDir:  parent,
		workDir:  workDir,
		cmd:      cmd,
		stdin:    stdin,
		stdinBuf: bufio.NewWriter(stdin),
		pending:  map[string]chan []byte{},
		exited:   make(chan struct{}),
	}
	// Drain both pipes to EOF before Wait. Wait before the reads finish can
	// deadlock once the pipe buffers fill.
	var pipes sync.WaitGroup
	pipes.Add(2)
	go func() {
		defer pipes.Done()
		sess.readStdout(stdout)
	}()
	go func() {
		defer pipes.Done()
		sess.readStderr(stderr)
	}()
	go func() {
		pipes.Wait()
		_ = cmd.Wait()
		sess.finish()
		close(sess.exited)
	}()
	return sess, nil
}

func (s *Session) readStderr(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		slog.Debug("pi stderr", slog.String("session_id", s.id), slog.String("line", sc.Text()))
	}
}

func (s *Session) readStdout(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
	for sc.Scan() {
		line := append([]byte(nil), sc.Bytes()...)
		s.handle(line)
	}
}

func (s *Session) handle(line []byte) {
	var env rpcEnvelope
	if err := json.Unmarshal(line, &env); err != nil {
		slog.Debug("pi rpc ignored", slog.String("session_id", s.id), slog.String("error", err.Error()))
		return
	}
	if env.Type == "response" && env.ID != "" {
		s.deliver(env.ID, line)
		return
	}
	switch env.Type {
	case "extension_ui_request":
		// No interactive UI on the host. Cancel rather than running a tool.
		_ = s.writeJSON(map[string]any{
			"type":      "extension_ui_response",
			"id":        env.ID,
			"cancelled": true,
		})
	case "message_update":
		s.onAssistant(env.Assistant)
	case "agent_settled":
		s.onSettled(env.Aborted)
	default:
		// Session events we do not render (agent_start, turn_end, ...) stay
		// off the chat channel. They are not host commands.
	}
}

func (s *Session) onAssistant(ev *assistantEvent) {
	if ev == nil {
		return
	}
	switch ev.Type {
	case "text_delta":
		if s.policyFailed.Load() || s.userAborted.Load() || ev.Delta == "" {
			return
		}
		s.publish(types.WS_EVENT_ASSISTANT_CONTINUE, ev.Delta, types.MESSAGE_TYPE_TEXT)
	case "toolcall_start", "toolcall_end":
		name := ev.ToolName
		if name == "" && ev.ToolCall != nil {
			name = ev.ToolCall.Name
		}
		if !toolAllowed(name) {
			s.rejectRuntime(name)
			return
		}
		event := types.WS_EVENT_TOOL_INIT
		if ev.Type == "toolcall_end" {
			event = types.WS_EVENT_TOOL_DONE
		}
		s.publish(event, name, types.MESSAGE_TYPE_TOOL_TIPS)
	}
}

func (s *Session) rejectRuntime(name string) {
	if !s.policyFailed.CompareAndSwap(false, true) {
		return
	}
	slog.Warn("pi runtime tool rejected",
		slog.String("session_id", s.id),
		slog.String("space_id", s.spaceID),
		slog.String("tool", name))
	s.publishFail("tool not allowed: " + name)
	_ = s.writeJSON(map[string]any{"id": nextCommandID(), "type": "abort"})
}

func (s *Session) onSettled(aborted bool) {
	if s.policyFailed.Load() {
		s.publishFail("pi run aborted")
		return
	}
	if aborted || s.userAborted.Load() {
		return
	}
	s.doneOnce.Do(func() {
		s.publish(types.WS_EVENT_ASSISTANT_DONE, "", types.MESSAGE_TYPE_TEXT)
	})
}

func (s *Session) publishFail(reason string) {
	s.failOnce.Do(func() {
		s.publish(types.WS_EVENT_ASSISTANT_FAILED, reason, types.MESSAGE_TYPE_TEXT)
	})
}

func (s *Session) publish(event types.WsEventType, message string, msgType types.MessageType) {
	if s.pub == nil {
		return
	}
	complete := int32(0)
	if event == types.WS_EVENT_ASSISTANT_DONE || event == types.WS_EVENT_ASSISTANT_FAILED || event == types.WS_EVENT_TOOL_DONE {
		complete = 1
	}
	err := s.pub.PublishStreamMessage(s.topic, event, &types.StreamMessage{
		SessionID: s.id,
		Message:   message,
		Complete:  complete,
		MsgType:   msgType,
	})
	if err != nil {
		slog.Warn("pi publish failed",
			slog.String("session_id", s.id),
			slog.String("error", err.Error()))
	}
}

func (s *Session) call(ctx context.Context, payload map[string]any) ([]byte, error) {
	id, _ := payload["id"].(string)
	if id == "" {
		return nil, errors.New("rpc command missing id")
	}
	ch := make(chan []byte, 1)
	s.pendingMu.Lock()
	if s.pending == nil {
		s.pending = map[string]chan []byte{}
	}
	s.pending[id] = ch
	s.pendingMu.Unlock()
	if err := s.writeJSON(payload); err != nil {
		s.dropPending(id)
		return nil, err
	}
	select {
	case raw := <-ch:
		return raw, nil
	case <-ctx.Done():
		s.dropPending(id)
		return nil, ctx.Err()
	case <-s.exited:
		s.dropPending(id)
		return nil, errors.New("pi process exited")
	}
}

func (s *Session) deliver(id string, line []byte) {
	s.pendingMu.Lock()
	ch := s.pending[id]
	delete(s.pending, id)
	s.pendingMu.Unlock()
	if ch != nil {
		ch <- line
	}
}

func (s *Session) dropPending(id string) {
	s.pendingMu.Lock()
	delete(s.pending, id)
	s.pendingMu.Unlock()
}

func (s *Session) writeJSON(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.closed.Load() || s.stdinBuf == nil {
		return io.ErrClosedPipe
	}
	if _, err := s.stdinBuf.Write(append(raw, '\n')); err != nil {
		return err
	}
	return s.stdinBuf.Flush()
}

func (s *Session) touch() {
	s.timerMu.Lock()
	defer s.timerMu.Unlock()
	if s.idle != nil {
		s.idle.Stop()
	}
	s.idle = time.AfterFunc(idleTimeout, func() {
		slog.Info("pi session idle timeout", slog.String("session_id", s.id))
		s.shutdown()
	})
}

func (s *Session) shutdown() {
	if !s.closed.CompareAndSwap(false, true) {
		return
	}
	s.writeMu.Lock()
	if s.stdinBuf != nil {
		_ = s.stdinBuf.Flush()
	}
	if s.stdin != nil {
		_ = s.stdin.Close()
		s.stdin = nil
		s.stdinBuf = nil
	}
	s.writeMu.Unlock()
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
	}
}

func (s *Session) waitExit() {
	<-s.exited
}

func (s *Session) finish() {
	s.finishOnce.Do(func() {
		s.timerMu.Lock()
		if s.idle != nil {
			s.idle.Stop()
		}
		s.timerMu.Unlock()
		unregister(s)
		if s.rootDir != "" {
			_ = os.RemoveAll(s.rootDir)
		}
	})
}

func mergeEnv(overrides map[string]string) []string {
	base := os.Environ()
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		key, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if _, replaced := overrides[key]; replaced {
			continue
		}
		out = append(out, kv)
	}
	for key, val := range overrides {
		out = append(out, key+"="+val)
	}
	return out
}

func writePiHome(homeDir, mcpURL, llmURL string) error {
	dir := filepath.Join(homeDir, ".pi", "agent")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	mcpCfg := map[string]any{
		"mcpServers": map[string]any{
			mcpServerName: map[string]any{
				"url": mcpURL,
				"headers": map[string]string{
					"Authorization": "Bearer ${QUKA_MCP_AUTHORIZATION}",
					"X-Space-ID":    "${QUKA_MCP_SPACE_ID}",
				},
			},
		},
	}
	modelCfg := map[string]any{
		"providers": map[string]any{
			piProviderID: map[string]any{
				"baseUrl":    llmURL,
				"api":        "openai-completions",
				"apiKey":     "$QUKA_LLM_API_KEY",
				"authHeader": true,
				"models": []map[string]any{
					{
						"id":            piModelID,
						"name":          "Quka",
						"reasoning":     false,
						"input":         []string{"text"},
						"contextWindow": 128000,
						"maxTokens":     8192,
						"cost": map[string]int{
							"input": 0, "output": 0, "cacheRead": 0, "cacheWrite": 0,
						},
					},
				},
			},
		},
	}
	if err := writeJSONFile(filepath.Join(dir, "mcp.json"), mcpCfg); err != nil {
		return err
	}
	return writeJSONFile(filepath.Join(dir, "models.json"), modelCfg)
}

func writeJSONFile(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(raw, '\n'), 0o600)
}

type rpcEnvelope struct {
	ID        string          `json:"id"`
	Type      string          `json:"type"`
	Aborted   bool            `json:"aborted"`
	Assistant *assistantEvent `json:"assistantMessageEvent"`
}

type assistantEvent struct {
	Type     string `json:"type"`
	Delta    string `json:"delta"`
	ToolName string `json:"toolName"`
	ToolCall *struct {
		Name string `json:"name"`
	} `json:"toolCall"`
}
