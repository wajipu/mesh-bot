package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"mesh-bot/internal/protocol"
)

// Server implements a lightweight, zero-dependency MCP stdio JSON-RPC 2.0 server
// backed by the local MeshBot daemon HTTP API (default 127.0.0.1:19820).
type Server struct {
	localAPIURL string
	hubURL      string
	httpClient  *http.Client
}

// NewServer creates an MCP stdio server targeting localAPIAddr (e.g. "127.0.0.1:19820").
func NewServer(localAPIAddr, hubURL string) *Server {
	if !strings.HasPrefix(localAPIAddr, "http://") && !strings.HasPrefix(localAPIAddr, "https://") {
		localAPIAddr = "http://" + localAPIAddr
	}
	return &Server{
		localAPIURL: strings.TrimRight(localAPIAddr, "/"),
		hubURL:      strings.TrimRight(hubURL, "/"),
		httpClient:  &http.Client{Timeout: 15 * time.Second},
	}
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// ServeStdio reads newline-delimited JSON-RPC messages from stdin and writes responses to stdout.
func (s *Server) ServeStdio(ctx context.Context) error {
	return s.Serve(ctx, os.Stdin, os.Stdout)
}

// Serve runs the JSON-RPC loop over arbitrary io.Reader / io.Writer (convenient for testing).
func (s *Server) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	enc := json.NewEncoder(w)

	for scanner.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			_ = enc.Encode(rpcResponse{
				JSONRPC: "2.0",
				Error:   &rpcError{Code: -32700, Message: "parse error: " + err.Error()},
			})
			continue
		}
		// Notifications have no ID and expect no response
		if len(req.ID) == 0 || string(req.ID) == "null" {
			continue
		}
		resp := s.handle(ctx, req)
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
	return scanner.Err()
}

func (s *Server) handle(ctx context.Context, req rpcRequest) rpcResponse {
	switch req.Method {
	case "initialize":
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": "2024-11-05",
				"capabilities": map[string]any{
					"tools": map[string]any{},
				},
				"serverInfo": map[string]any{
					"name":    "mesh-bot",
					"version": "0.1.0",
				},
			},
		}

	case "ping":
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}

	case "tools/list":
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{"tools": toolDefinitions()},
		}

	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32602, Message: err.Error()}}
		}
		out, isErr := s.callTool(ctx, p.Name, p.Arguments)
		text, _ := json.MarshalIndent(out, "", "  ")
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"isError": isErr,
				"content": []map[string]any{
					{"type": "text", "text": string(text)},
				},
			},
		}

	default:
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32601, Message: "method not found: " + req.Method},
		}
	}
}

func toolDefinitions() []map[string]any {
	return []map[string]any{
		{
			"name":        "mesh_status",
			"description": "查询 MeshBot 当前在线内网队友、正在执行的审查/护盘任务、跨人冲突雷达与最近代码自检结果。",
			"inputSchema": map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		{
			"name":        "mesh_review_local",
			"description": "异步触发本地仓库的代码自检与全员跨人冲突检测。默认异步秒返（wait=false），并可绑定当前 agent_session（如 agy:<id> / claude:<id> / codex:<id>），以便自动修复 Loop 优先恢复原会话上下文。",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo_path":     map[string]any{"type": "string", "description": "本地 Git 仓库绝对路径（留空则扫描所有已启用的监听项目）"},
					"agent_session": map[string]any{"type": "string", "description": "可选：发起本次改动的 Agent 会话标识，如 agy:<id>、claude:<id>、codex:<id>"},
					"wait":          map[string]any{"type": "boolean", "description": "是否等待结果返回（默认 false 异步秒返）"},
				},
			},
		},
		{
			"name":        "mesh_check_conflicts",
			"description": "异步通知所有在线队友的 MeshBot 重新扫描最新代码并对比冲突（默认 wait=false 立即返回当前已知冲突与触发状态）。",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"wait": map[string]any{"type": "boolean", "description": "是否短暂等待新冲突结果（默认 false 异步秒返）"},
				},
			},
		},
		{
			"name":        "mesh_trigger_autofix",
			"description": "异步启动指定自检报告的闭环自动修复 Loop（优先恢复绑定的 agent_session 原会话，失败时自动兜底本机 AI CLI）。",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"report_id": map[string]any{"type": "string", "description": "来自 mesh_status 中 reviews[].report_id 的自检报告 ID"},
				},
				"required": []string{"report_id"},
			},
		},
		{
			"name":        "mesh_resolve_conflict",
			"description": "标记指定的跨人冲突已协商对齐，解除冲突告警状态。",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"report_id": map[string]any{"type": "string", "description": "来自 mesh_status 中 conflicts[].report_id 的冲突报告 ID"},
				},
				"required": []string{"report_id"},
			},
		},
	}
}

func (s *Server) callTool(ctx context.Context, name string, args map[string]any) (any, bool) {
	switch name {
	case "mesh_status":
		st, err := s.fetchState(ctx)
		if err != nil {
			return map[string]any{"error": err.Error()}, true
		}
		return st, false

	case "mesh_review_local":
		repoPath, _ := args["repo_path"].(string)
		agentSession, _ := args["agent_session"].(string)
		wait, _ := args["wait"].(bool)

		resp, err := s.postLocal(ctx, "/api/v1/trigger/commit", map[string]any{
			"repo_path":     repoPath,
			"agent_session": agentSession,
		})
		if err != nil {
			return map[string]any{"error": err.Error()}, true
		}
		if !wait {
			return map[string]any{
				"ok":            true,
				"async":         true,
				"agent_session": agentSession,
				"trigger":       resp,
				"message":       "已异步触发本地自检与队友护盘对比，可继续工作或稍后调用 mesh_status 查看结果。",
			}, false
		}
		// Optional synchronous wait up to 60s
		deadline := time.Now().Add(60 * time.Second)
		time.Sleep(1500 * time.Millisecond)
		for time.Now().Before(deadline) {
			st, err := s.fetchState(ctx)
			if err == nil && !anyRunning(st) {
				return st, false
			}
			time.Sleep(1500 * time.Millisecond)
		}
		st, _ := s.fetchState(ctx)
		return map[string]any{"timeout": true, "state": st}, false

	case "mesh_check_conflicts":
		wait, _ := args["wait"].(bool)
		resp, err := s.postLocal(ctx, "/api/v1/trigger/check-all", map[string]any{})
		if err != nil {
			return map[string]any{"error": err.Error()}, true
		}
		if wait {
			time.Sleep(3 * time.Second)
		}
		st, _ := s.fetchState(ctx)
		return map[string]any{
			"ok":        true,
			"async":     !wait,
			"trigger":   resp,
			"conflicts": st.Conflicts,
			"message":   "已异步向所有在线队友下发最新代码重检指令。",
		}, false

	case "mesh_trigger_autofix":
		reportID, _ := args["report_id"].(string)
		if strings.TrimSpace(reportID) == "" {
			return map[string]any{"error": "report_id is required"}, true
		}
		resp, err := s.postLocal(ctx, "/api/v1/trigger/autofix", map[string]any{
			"report_id": reportID,
		})
		if err != nil {
			return map[string]any{"error": err.Error()}, true
		}
		return map[string]any{
			"ok":        true,
			"async":     true,
			"report_id": reportID,
			"response":  resp,
			"message":   "已异步启动闭环自动修复 Loop，可在 MeshBot 状态栏「看板 → 执行中」实时查看流式进度。",
		}, false

	case "mesh_resolve_conflict":
		reportID, _ := args["report_id"].(string)
		if strings.TrimSpace(reportID) == "" {
			return map[string]any{"error": "report_id is required"}, true
		}
		resp, err := s.postLocal(ctx, "/api/v1/conflicts/resolve", map[string]any{
			"report_id": reportID,
		})
		if err != nil {
			return map[string]any{"error": err.Error()}, true
		}
		return map[string]any{"ok": true, "response": resp}, false

	default:
		return map[string]any{"error": "unknown tool: " + name}, true
	}
}

func (s *Server) fetchState(ctx context.Context) (*protocol.HubState, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.localAPIURL+"/api/v1/state", nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		if s.hubURL != "" {
			req2, _ := http.NewRequestWithContext(ctx, http.MethodGet, s.hubURL+"/api/v1/state", nil)
			resp, err = s.httpClient.Do(req2)
		}
		if err != nil {
			return nil, fmt.Errorf("连接本机 MeshBot 失败（请确认 MeshBot.app 正在运行）: %w", err)
		}
	}
	defer resp.Body.Close()
	var st protocol.HubState
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		return nil, err
	}
	return &st, nil
}

func (s *Server) postLocal(ctx context.Context, path string, payload any) (map[string]any, error) {
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.localAPIURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("调用本机 MeshBot 失败（请确认 MeshBot.app 正在运行）: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out, nil
}

func anyRunning(st *protocol.HubState) bool {
	if st == nil {
		return false
	}
	for _, r := range st.Reviews {
		if r.Status == protocol.ReviewRunning {
			return true
		}
	}
	for _, c := range st.Conflicts {
		if c.Status == protocol.ConflictRunning {
			return true
		}
	}
	return false
}
