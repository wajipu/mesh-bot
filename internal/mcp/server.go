package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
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
			"description": "触发本地仓库的代码自检与跨人冲突检测。支持 wait=true 等待审查完成并直接返回类似 koklam-pr-bot 的精简结构化结论（verdict: PASS / CHANGES_REQUESTED / NEEDS_DECISION、findings、fix_prompt、conflicts），也支持 wait=false 异步秒返。",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo_path":     map[string]any{"type": "string", "description": "本地 Git 仓库绝对路径（留空则扫描所有已启用的监听项目）"},
					"agent_session": map[string]any{"type": "string", "description": "可选：发起本次改动的 Agent 会话标识，如 agy:<id>、claude:<id>、codex:<id>"},
					"wait":          map[string]any{"type": "boolean", "description": "是否等待审查完成并返回精简 verdict（推荐 true；默认 false 异步秒返）"},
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
		{
			"name":        "mesh_create_issue",
			"description": "在云效 Projex 创建一条机器人专属任务（自动加 [MeshBot] 前缀），自动绑定到当前监听项目与看板，并默认同步任务卡片到飞书群。",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"subject":     map[string]any{"type": "string", "description": "任务标题"},
					"description": map[string]any{"type": "string", "description": "可选：Markdown 格式任务背景/验收目标"},
					"repo_path":   map[string]any{"type": "string", "description": "可选：要绑定的本地 Git 仓库路径（留空则绑定第一个启用项目）"},
					"sync_feishu": map[string]any{"type": "boolean", "description": "是否同步建单卡片到飞书群（默认 true）"},
				},
				"required": []string{"subject"},
			},
		},
		{
			"name":        "mesh_update_issue_stage",
			"description": "更新已关联云效工单的阶段状态（支持 待处理/处理中/已阻塞/已完成/已取消 或 todo/in_progress/blocked/done/canceled），自动写入云效评论、刷新看板卡片并同步阶段卡片到飞书群。",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"stage":       map[string]any{"type": "string", "description": "目标阶段：待处理 / 处理中 / 已阻塞 / 已完成 / 已取消（或 todo / in_progress / blocked / done / canceled）"},
					"summary":     map[string]any{"type": "string", "description": "本阶段进展摘要（会同步写入云效评论和飞书群卡片）"},
					"workitem_id": map[string]any{"type": "string", "description": "可选：云效工作项 ID 或编号（如 UVUN-1900）；留空则自动使用当前项目已关联的工单"},
					"repo_path":   map[string]any{"type": "string", "description": "可选：本地 Git 仓库路径"},
					"sync_feishu": map[string]any{"type": "boolean", "description": "是否同步阶段流转卡片到飞书群（默认 true）"},
				},
				"required": []string{"stage"},
			},
		},
		{
			"name":        "mesh_unlink_issue",
			"description": "取消本地监听项目与云效工单的关联，从看板移除该工单绑定。",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"target": map[string]any{"type": "string", "description": "可选：工单编号（如 UVUN-1898）或本地仓库路径；留空则取消所有关联"},
				},
			},
		},
		{
			"name":        "mesh_create_mr",
			"description": "在自检通过后，向云效 Codeup 开发分支创建合并请求（MR/PR，自动关联当前项目绑定的云效工单），创建后流程暂停，不自动合并。",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo_path":     map[string]any{"type": "string", "description": "本地 Git 仓库绝对路径"},
					"target_branch": map[string]any{"type": "string", "description": "目标开发分支（留空则自动选择 develop / dev / main / master）"},
					"title":         map[string]any{"type": "string", "description": "可选：MR 标题"},
					"description":   map[string]any{"type": "string", "description": "可选：MR 描述"},
				},
			},
		},
		{
			"name":        "mesh_thread_context",
			"description": "读取飞书研发群实时监听到的协作会话与 @我 / @露娜 上下文（按话题串聚合：包含原消息、全部引用回复、发信人姓名、@提及对象与关联云效工单号）。当需要读取同事在群里刚拍板的方案、反馈的问题或恢复阻塞任务时调用。",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"issue_key":    map[string]any{"type": "string", "description": "可选：按云效工单编号过滤（如 UVUN-1901）"},
					"mention_only": map[string]any{"type": "boolean", "description": "可选：仅返回包含 @当前用户 或 @露娜/@MeshBot 的话题串及其完整上下文"},
					"query":        map[string]any{"type": "string", "description": "可选：关键词搜索（匹配正文、发信人或 @对象）"},
					"limit":        map[string]any{"type": "integer", "description": "可选：最多返回多少条话题串（默认 15）"},
				},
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
		// Synchronous wait up to 180s and return a concise koklam-pr-bot-style structured verdict
		deadline := time.Now().Add(180 * time.Second)
		time.Sleep(2 * time.Second)
		for time.Now().Before(deadline) {
			st, err := s.fetchState(ctx)
			if err == nil && !anyRunning(st) {
				res := buildReviewVerdict(st)
				s.attachFeishuInbox(ctx, res, repoPath, "", agentSession)
				return res, false
			}
			time.Sleep(2 * time.Second)
		}
		st, _ := s.fetchState(ctx)
		out := buildReviewVerdict(st)
		out["timeout"] = true
		s.attachFeishuInbox(ctx, out, repoPath, "", agentSession)
		return out, false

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

	case "mesh_create_issue":
		subject, _ := args["subject"].(string)
		if strings.TrimSpace(subject) == "" {
			return map[string]any{"error": "subject is required"}, true
		}
		payload := map[string]any{
			"subject":     subject,
			"description": args["description"],
			"repo_path":   args["repo_path"],
		}
		if v, ok := args["sync_feishu"].(bool); ok {
			payload["sync_feishu"] = v
		}
		resp, err := s.postLocal(ctx, "/api/v1/issues/create", payload)
		if err != nil {
			return map[string]any{"error": err.Error()}, true
		}
		return resp, false

	case "mesh_update_issue_stage":
		stage, _ := args["stage"].(string)
		if strings.TrimSpace(stage) == "" {
			return map[string]any{"error": "stage is required"}, true
		}
		payload := map[string]any{
			"stage":       stage,
			"summary":     args["summary"],
			"workitem_id": args["workitem_id"],
			"repo_path":   args["repo_path"],
		}
		if v, ok := args["sync_feishu"].(bool); ok {
			payload["sync_feishu"] = v
		}
		resp, err := s.postLocal(ctx, "/api/v1/issues/stage", payload)
		if err != nil {
			return map[string]any{"error": err.Error()}, true
		}
		ik, _ := args["workitem_id"].(string)
		rp, _ := args["repo_path"].(string)
		s.attachFeishuInbox(ctx, resp, rp, ik, "")
		return resp, false

	case "mesh_unlink_issue":
		target, _ := args["target"].(string)
		resp, err := s.postLocal(ctx, "/api/v1/issues/unlink", map[string]any{"target": target})
		if err != nil {
			return map[string]any{"error": err.Error()}, true
		}
		return resp, false

	case "mesh_create_mr":
		resp, err := s.postLocal(ctx, "/api/v1/mr/create", map[string]any{
			"repo_path":     args["repo_path"],
			"target_branch": args["target_branch"],
			"title":         args["title"],
			"description":   args["description"],
		})
		if err != nil {
			return map[string]any{"error": err.Error()}, true
		}
		rp, _ := args["repo_path"].(string)
		s.attachFeishuInbox(ctx, resp, rp, "", "")
		return resp, false

	case "mesh_thread_context":
		st, err := s.fetchState(ctx)
		if err != nil {
			return map[string]any{"error": err.Error()}, true
		}
		issueKey, _ := args["issue_key"].(string)
		mentionOnly, _ := args["mention_only"].(bool)
		query, _ := args["query"].(string)
		limit := 15
		if v, ok := args["limit"].(float64); ok && int(v) > 0 {
			limit = int(v)
		}
		return buildThreadContext(st, issueKey, mentionOnly, query, limit), false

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

func buildReviewVerdict(st *protocol.HubState) map[string]any {
	out := map[string]any{
		"verdict": "PASS",
	}
	if st == nil {
		return out
	}

	var activeConflicts []protocol.ConflictReport
	for _, c := range st.Conflicts {
		if c.Status == protocol.ConflictText || c.Status == protocol.ConflictSemantic || c.Status == protocol.ConflictBoth {
			activeConflicts = append(activeConflicts, c)
		}
	}
	if len(activeConflicts) > 0 {
		out["conflicts"] = activeConflicts
	}

	if len(st.Reviews) > 0 {
		r := st.Reviews[0]
		out["report_id"] = r.ReportID
		out["repo"] = r.RepoName
		out["branch"] = r.Branch
		out["provider"] = r.Provider
		out["summary"] = r.Summary
		out["findings"] = r.Findings
		out["fix_prompt"] = r.FixPrompt
		if r.LinkedIssue != nil {
			out["linked_issue"] = r.LinkedIssue
		}
		switch r.Status {
		case protocol.ReviewPass:
			if len(activeConflicts) > 0 {
				out["verdict"] = "CHANGES_REQUESTED"
				out["next_action"] = "代码自检通过但存在跨人冲突，请先与队友对齐冲突后再提 MR。"
			} else {
				out["verdict"] = "PASS"
				out["next_action"] = "自检与护盘均已通过，可调用 mesh_create_mr 向开发分支创建云效 MR（创建后暂停等待人工合并）。"
			}
		case protocol.ReviewNeedsDecision:
			out["verdict"] = "NEEDS_DECISION"
			out["next_action"] = "需要业务/接口拍板，请向用户确认。"
		case protocol.ReviewError:
			out["verdict"] = "ERROR"
			out["next_action"] = "审查执行异常，请检查本地 AI CLI 或重试。"
		default:
			out["verdict"] = "CHANGES_REQUESTED"
			out["next_action"] = "请将 findings 修复项返回给用户/开发 Agent 修复，修复提交后再次调用 mesh_review_local 复审。"
		}
	}
	return out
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

// buildThreadContext aggregates Feishu group/thread messages into chronological conversation threads
// so coding Agents can pull complete @mention / teammate feedback context directly into their session.
func buildThreadContext(st *protocol.HubState, issueKey string, mentionOnly bool, query string, limit int) map[string]any {
	if st == nil {
		return map[string]any{"total_threads": 0, "threads": []any{}}
	}
	issueKey = strings.ToUpper(strings.TrimSpace(issueKey))
	queryLower := strings.ToLower(strings.TrimSpace(query))
	selfName := ""
	if st.SelfPeer != nil {
		selfName = strings.ToLower(strings.TrimSpace(st.SelfPeer.DisplayName))
	}

	// Group messages by root conversation key (RootID if present, otherwise MessageID).
	type threadBucket struct {
		rootID       string
		issueKey     string
		mentionedMe  bool
		mentionedBot bool
		latestAt     time.Time
		messages     []protocol.ThreadMessage
	}
	buckets := make(map[string]*threadBucket)
	for _, tm := range st.ThreadMessages {
		key := tm.RootID
		if key == "" {
			key = tm.MessageID
		}
		if key == "" {
			key = "misc"
		}
		b, ok := buckets[key]
		if !ok {
			b = &threadBucket{rootID: key}
			buckets[key] = b
		}
		b.messages = append(b.messages, tm)
		if b.issueKey == "" && tm.IssueKey != "" {
			b.issueKey = strings.ToUpper(tm.IssueKey)
		}
		if tm.CreatedAt.After(b.latestAt) {
			b.latestAt = tm.CreatedAt
		}
		for _, m := range tm.Mentions {
			ml := strings.ToLower(strings.TrimSpace(m))
			if ml == "" {
				continue
			}
			if selfName != "" && (strings.Contains(ml, selfName) || strings.Contains(selfName, ml)) {
				b.mentionedMe = true
			}
			if strings.Contains(m, "露娜") || strings.Contains(ml, "meshbot") || strings.Contains(ml, "luna") {
				b.mentionedBot = true
			}
		}
	}

	// Sort threads newest-first by latest message timestamp.
	var list []*threadBucket
	for _, b := range buckets {
		if issueKey != "" && b.issueKey != issueKey {
			// Also check if any message text mentions the issueKey directly
			found := false
			for _, m := range b.messages {
				if strings.Contains(strings.ToUpper(m.Text), issueKey) {
					found = true
					break
				}
			}
			if !found {
				continue
			}
		}
		if mentionOnly && !b.mentionedMe && !b.mentionedBot {
			// Fallback: check if any message in the thread has @mentions when selfName isn't matched (e.g. Chinese full name)
			hasAnyMention := false
			for _, m := range b.messages {
				if len(m.Mentions) > 0 {
					hasAnyMention = true
					break
				}
			}
			if !hasAnyMention {
				continue
			}
		}
		if queryLower != "" {
			matched := false
			for _, m := range b.messages {
				if strings.Contains(strings.ToLower(m.Text), queryLower) ||
					strings.Contains(strings.ToLower(m.SenderName), queryLower) ||
					strings.Contains(strings.ToLower(strings.Join(m.Mentions, " ")), queryLower) {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		// Order messages chronologically (oldest -> newest) inside each thread for natural reading
		sort.Slice(b.messages, func(i, j int) bool {
			return b.messages[i].CreatedAt.Before(b.messages[j].CreatedAt)
		})
		list = append(list, b)
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].latestAt.After(list[j].latestAt)
	})
	if limit > 0 && len(list) > limit {
		list = list[:limit]
	}

	threadsOut := make([]map[string]any, 0, len(list))
	for _, b := range list {
		msgs := make([]map[string]any, 0, len(b.messages))
		for _, m := range b.messages {
			sender := m.SenderName
			if sender == "" {
				sender = m.SenderID
			}
			msgs = append(msgs, map[string]any{
				"message_id":  m.MessageID,
				"sender":      sender,
				"mentions":    m.Mentions,
				"text":        m.Text,
				"created_at":  m.CreatedAt.Local().Format("2006-01-02 15:04:05"),
			})
		}
		threadsOut = append(threadsOut, map[string]any{
			"root_id":       b.rootID,
			"issue_key":     b.issueKey,
			"mentioned_me":  b.mentionedMe,
			"mentioned_bot": b.mentionedBot,
			"message_count": len(msgs),
			"latest_at":     b.latestAt.Local().Format("2006-01-02 15:04:05"),
			"messages":      msgs,
		})
	}
	return map[string]any{
		"total_threads": len(threadsOut),
		"threads":       threadsOut,
	}
}

// attachFeishuInbox opportunistically fetches unread Feishu messages for the active repo/issue
// and attaches them as `feishu_inbox` on MCP tool responses so running Agents see live teammate feedback automatically.
func (s *Server) attachFeishuInbox(ctx context.Context, out map[string]any, repoPath, issueKey, sessionID string) {
	if out == nil {
		return
	}
	q := url.Values{}
	if strings.TrimSpace(repoPath) != "" {
		q.Set("repo", strings.TrimSpace(repoPath))
	}
	if strings.TrimSpace(issueKey) != "" {
		q.Set("issue", strings.TrimSpace(issueKey))
	}
	if strings.TrimSpace(sessionID) != "" {
		q.Set("session", strings.TrimSpace(sessionID))
	}
	q.Set("mark_read", "true")

	qCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(qCtx, http.MethodGet, s.localAPIURL+"/api/v1/inbox?"+q.Encode(), nil)
	if err != nil {
		return
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	var inbox struct {
		Count    int              `json:"count"`
		IssueKey string           `json:"issue_key"`
		Messages []map[string]any `json:"messages"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&inbox); err == nil && inbox.Count > 0 {
		out["feishu_inbox"] = map[string]any{
			"notice":    "检测到飞书研发群有新的同事反馈/@提及，请先核对以下最新口径再决定下一步操作",
			"issue_key": inbox.IssueKey,
			"messages":  inbox.Messages,
		}
	}
}
