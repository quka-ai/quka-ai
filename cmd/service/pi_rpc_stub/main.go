// Command pi is the test double for `pi --mode rpc`.
//
// It is not a production binary and it is not started by the server image.
// Contract tests prepend this executable to PATH under the name `pi`.
// The session host must exec `pi` by name (PATH lookup) and let the child
// inherit the test process environment, including QUKA_PI_STUB_MODE and
// QUKA_PI_STUB_TRACE.
//
// Stdin and stdout are JSONL, one object per line, matching the public Pi RPC
// records the bridge is expected to speak:
//
//	stdin  {"id":"...","type":"get_state"}
//	stdout {"id":"...","type":"response","command":"get_state","success":true,"data":{"tools":[{"name":"..."}]}}
//	stdin  {"id":"...","type":"prompt","message":"..."}
//	stdout {"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"..."}}
//	stdout {"type":"message_update","assistantMessageEvent":{"type":"toolcall_start","toolName":"bash","id":"call-1"}}
//	stdout {"type":"agent_settled","aborted":false}
//	stdin  {"type":"abort"}
//	stdin  {"type":"bash","command":"..."}  // the host must not send this
//
// get_state data.tools is the startup self-check feed (plan: get_state or
// equivalent). MCP and LLM endpoints are discovered from the child environment,
// argv, and any JSON file argv points at. The stub never reads credentials out
// of the user prompt text.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	defaultDelta1   = "Hel"
	defaultDelta2   = "lo-from-pi"
	defaultPartial  = "partial-pi"
	defaultTrailing = "STUB_SHOULD_NOT_APPEAR"
	defaultFragment = "pi-memory-fragment"
)

func main() {
	mode := getenv("QUKA_PI_STUB_MODE", "clean")
	cfg := discover()
	tools := toolsFor(mode)
	tr := newTrace(os.Getenv("QUKA_PI_STUB_TRACE"))
	tr.write("ready", map[string]any{
		"mode":   mode,
		"tools":  tools,
		"argv":   os.Args,
		"mcp":    cfg.mcpURL,
		"space":  cfg.space,
		"auth":   cfg.auth,
		"llm":    cfg.llm,
		"config": cfg.blobs,
	})

	// Tests spawn one stub per session. Exit if the host never closes stdin
	// so a failed self-check does not leave the process behind.
	go func() {
		time.Sleep(8 * time.Second)
		os.Exit(0)
	}()

	lines := make(chan string, 32)
	go readLines(os.Stdin, lines)

	aborted := make(chan struct{})
	var abortOnce sync.Once
	signalAbort := func() {
		abortOnce.Do(func() { close(aborted) })
	}

	for line := range lines {
		tr.write("stdin", map[string]any{"line": line})
		var cmd map[string]any
		if err := json.Unmarshal([]byte(line), &cmd); err != nil {
			continue
		}
		kind, _ := cmd["type"].(string)
		switch kind {
		case "abort":
			signalAbort()
			writeOut(map[string]any{"id": cmd["id"], "type": "response", "command": "abort", "success": true})
		case "abort_bash":
			tr.write("bash_command", map[string]any{"line": line})
			writeOut(map[string]any{"id": cmd["id"], "type": "response", "command": "abort_bash", "success": false, "error": "host bash is rejected"})
		case "bash":
			tr.write("bash_command", map[string]any{"line": line})
			writeOut(map[string]any{"id": cmd["id"], "type": "response", "command": "bash", "success": false, "error": "host bash is rejected"})
		case "get_state", "get_tools":
			writeOut(map[string]any{
				"id": cmd["id"], "type": "response", "command": "get_state", "success": true,
				"data": map[string]any{"tools": toolObjects(tools), "sessionFile": nil},
			})
		case "prompt":
			message, _ := cmd["message"].(string)
			go handlePrompt(tr, cfg, mode, cmd["id"], message, aborted)
		default:
			tr.write("ignored_command", map[string]any{"type": kind})
		}
	}
}

func handlePrompt(tr *trace, cfg discovered, mode string, id any, message string, aborted <-chan struct{}) {
	writeOut(map[string]any{
		"id": id, "type": "response", "command": "prompt", "success": true,
		"data": map[string]any{"disposition": "started"},
	})
	if abortedNow(aborted) {
		settle(true)
		return
	}
	switch mode {
	case "extra":
		// The host should have refused this session before prompting.
		emitDeltas()
		settle(false)
	case "runtime":
		writeOut(map[string]any{
			"type": "message_update",
			"assistantMessageEvent": map[string]any{
				"type": "toolcall_start", "contentIndex": 0, "id": "call-bash", "toolName": "bash",
			},
		})
		select {
		case <-aborted:
			settle(true)
		case <-time.After(1500 * time.Millisecond):
			emitDeltas()
			settle(false)
		}
	case "slow":
		writeOut(textDelta(getenv("QUKA_PI_STUB_PARTIAL", defaultPartial)))
		select {
		case <-aborted:
			settle(true)
		case <-time.After(1500 * time.Millisecond):
			writeOut(textDelta(getenv("QUKA_PI_STUB_TRAILING", defaultTrailing)))
			settle(false)
		}
	default:
		if strings.Contains(message, "PI_MEMORY_ROUND") {
			fragment := getenv("QUKA_PI_STUB_FRAGMENT", defaultFragment)
			for _, call := range memoryCalls(fragment) {
				if abortedNow(aborted) {
					settle(true)
					return
				}
				writeOut(map[string]any{
					"type": "message_update",
					"assistantMessageEvent": map[string]any{
						"type": "toolcall_start", "contentIndex": 0, "id": "call-" + call.name, "toolName": call.name,
					},
				})
				callMCP(tr, cfg, call.name, call.args)
			}
		}
		callLLM(tr, cfg)
		if abortedNow(aborted) {
			settle(true)
			return
		}
		emitDeltas()
		settle(false)
	}
}

type mcpCall struct {
	name string
	args map[string]any
}

func memoryCalls(fragment string) []mcpCall {
	return []mcpCall{
		{"search_knowledges", map[string]any{"query": fragment}},
		{"get_knowledge", map[string]any{"id": "k-pi"}},
		{"create_knowledge", map[string]any{"content": fragment}},
		{"list_resources", map[string]any{}},
		{"get_resource", map[string]any{"id": "knowledge"}},
	}
}

func emitDeltas() {
	writeOut(textDelta(getenv("QUKA_PI_STUB_DELTA_1", defaultDelta1)))
	writeOut(textDelta(getenv("QUKA_PI_STUB_DELTA_2", defaultDelta2)))
}

func textDelta(delta string) map[string]any {
	return map[string]any{
		"type": "message_update",
		"assistantMessageEvent": map[string]any{
			"type": "text_delta", "contentIndex": 0, "delta": delta,
		},
	}
}

func settle(aborted bool) {
	writeOut(map[string]any{"type": "agent_settled", "aborted": aborted})
}

func abortedNow(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func callMCP(tr *trace, cfg discovered, name string, args map[string]any) {
	if cfg.mcpURL == "" {
		tr.write("mcp_unconfigured", map[string]any{"tool": name})
		return
	}
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      name,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": args,
		},
	})
	req, err := http.NewRequest(http.MethodPost, cfg.mcpURL, bytes.NewReader(body))
	if err != nil {
		tr.write("mcp_error", map[string]any{"tool": name, "error": err.Error()})
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if cfg.auth != "" {
		auth := cfg.auth
		if !strings.Contains(auth, " ") {
			auth = "Bearer " + auth
		}
		req.Header.Set("Authorization", auth)
	}
	if cfg.space != "" {
		req.Header.Set("X-Space-ID", cfg.space)
	}
	tr.write("mcp_call", map[string]any{"tool": name, "url": cfg.mcpURL, "space": cfg.space, "authorization": req.Header.Get("Authorization")})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		tr.write("mcp_error", map[string]any{"tool": name, "error": err.Error()})
		return
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	tr.write("mcp_status", map[string]any{"tool": name, "status": resp.StatusCode})
}

func callLLM(tr *trace, cfg discovered) {
	if cfg.llm == "" {
		tr.write("llm_missing", map[string]any{})
		return
	}
	endpoint := cfg.llm
	if !strings.Contains(endpoint, "/chat/completions") {
		endpoint = strings.TrimRight(endpoint, "/") + "/chat/completions"
	}
	body := []byte(`{"model":"quka-hermes","messages":[{"role":"user","content":"pi"}],"stream":false}`)
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		tr.write("llm_error", map[string]any{"error": err.Error(), "url": endpoint})
		return
	}
	req.Header.Set("Content-Type", "application/json")
	tr.write("llm_call", map[string]any{"url": endpoint})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		tr.write("llm_error", map[string]any{"error": err.Error(), "url": endpoint})
		return
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	tr.write("llm_status", map[string]any{"status": resp.StatusCode, "url": endpoint})
}

func toolsFor(mode string) []string {
	allow := splitEnv("QUKA_PI_STUB_ALLOW_TOOLS", "search_knowledges,get_knowledge,create_knowledge,list_resources,get_resource")
	if mode != "extra" {
		return allow
	}
	extra := splitEnv("QUKA_PI_STUB_EXTRA_TOOLS", "bash,powershell,read,write,edit,grep,find,ls,codemode,tool_search,create_resource,update_resource,delete_resource,update_knowledge,__memory__")
	return append(append([]string{}, allow...), extra...)
}

func toolObjects(names []string) []map[string]string {
	out := make([]map[string]string, 0, len(names))
	for _, name := range names {
		out = append(out, map[string]string{"name": name})
	}
	return out
}

func readLines(r io.Reader, dst chan<- string) {
	defer close(dst)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		dst <- line
	}
}

type discovered struct {
	mcpURL string
	space  string
	auth   string
	llm    string
	blobs  []string
}

func discover() discovered {
	var d discovered
	d.mcpURL = firstEnv("QUKA_MCP_URL", "MCP_URL")
	d.space = firstEnv("QUKA_MCP_SPACE_ID", "MCP_SPACE_ID")
	d.auth = firstEnv("QUKA_MCP_AUTHORIZATION", "MCP_AUTHORIZATION")
	d.llm = firstEnv("QUKA_LLM_BASE_URL", "OPENAI_BASE_URL", "LLM_BASE_URL")

	var blobs []string
	for _, env := range os.Environ() {
		blobs = append(blobs, env)
	}
	for _, arg := range os.Args[1:] {
		blobs = append(blobs, arg)
		fi, err := os.Stat(arg)
		if err != nil || fi.IsDir() {
			continue
		}
		raw, err := os.ReadFile(arg)
		if err == nil {
			blobs = append(blobs, string(raw))
		}
	}
	for _, pattern := range []string{"mcp.json", "mcp-config.json", ".pi-mcp.json"} {
		raw, err := os.ReadFile(pattern)
		if err == nil {
			blobs = append(blobs, string(raw))
		}
	}
	for _, blob := range blobs {
		absorb(blob, &d)
	}
	if d.space == "" && d.mcpURL != "" {
		if u, err := url.Parse(d.mcpURL); err == nil {
			d.space = u.Query().Get("space_id")
		}
	}
	d.blobs = blobs
	return d
}

func absorb(blob string, d *discovered) {
	trim := strings.TrimSpace(blob)
	if strings.HasPrefix(trim, "{") || strings.HasPrefix(trim, "[") {
		var v any
		if json.Unmarshal([]byte(trim), &v) == nil {
			walk(v, d)
		}
	}
	for _, field := range strings.Fields(blob) {
		if strings.Contains(field, "http://") || strings.Contains(field, "https://") {
			noteURL(strings.Trim(field, `"'`), d)
		}
	}
}

func walk(v any, d *discovered) {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			if s, ok := val.(string); ok {
				switch strings.ToLower(k) {
				case "authorization", "token", "access_token":
					if d.auth == "" && !strings.Contains(strings.ToLower(k), "refresh") {
						d.auth = s
					}
				case "x-space-id", "space_id", "spaceid":
					if d.space == "" {
						d.space = s
					}
				}
				noteURL(s, d)
			}
			walk(val, d)
		}
	case []any:
		for _, item := range t {
			walk(item, d)
		}
	}
}

func noteURL(s string, d *discovered) {
	if strings.Contains(s, "/mcp") && d.mcpURL == "" {
		d.mcpURL = s
	}
	if strings.Contains(s, "llm-gateway") && d.llm == "" {
		d.llm = s
	}
}

func firstEnv(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func splitEnv(key, fallback string) []string {
	raw := os.Getenv(key)
	if strings.TrimSpace(raw) == "" {
		raw = fallback
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

var outMu sync.Mutex

func writeOut(v map[string]any) {
	if id, ok := v["id"]; ok && id == nil {
		delete(v, "id")
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return
	}
	outMu.Lock()
	defer outMu.Unlock()
	_, _ = os.Stdout.Write(append(raw, '\n'))
	_ = os.Stdout.Sync()
}

type trace struct {
	mu   sync.Mutex
	path string
}

func newTrace(path string) *trace { return &trace{path: path} }

func (t *trace) write(event string, fields map[string]any) {
	if t == nil || t.path == "" {
		return
	}
	if fields == nil {
		fields = map[string]any{}
	}
	fields["event"] = event
	raw, err := json.Marshal(fields)
	if err != nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	f, err := os.OpenFile(t.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(raw, '\n'))
}
