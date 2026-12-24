package agent

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"mesh-bot/internal/ai"
	"mesh-bot/internal/config"
	"mesh-bot/internal/discovery"
	"mesh-bot/internal/gitops"
	"mesh-bot/internal/hub"
	"mesh-bot/internal/notify"
	"mesh-bot/internal/protocol"
	"mesh-bot/internal/updater"
	"mesh-bot/internal/yunxiao"
)

const maxLogLines = 80

// UpdateHandler is called whenever hub state changes or a user-facing notification is emitted.
type UpdateHandler func(state protocol.HubState, notif *protocol.Notification)

// Agent is the per-developer daemon that watches local repos, runs self-reviews with the
// developer's own AI CLI, guards local code against teammates' incoming changes, and syncs with Hub.
type Agent struct {
	mu           sync.RWMutex
	cfg          *config.Config
	cfgPath      string
	runner       *ai.Runner
	yx           *yunxiao.Client
	sem          chan struct{}
	embeddedHub  *hub.Hub
	localServer  *http.Server
	httpClient   *http.Client
	state         protocol.HubState
	logs          []string
	lastFP        map[string]string
	pendingFP     map[string]string
	pendingSince  map[string]time.Time
	activeReviews map[string]inFlightReview // repoID -> currently running self-review
	repoSessions     map[string]string         // repoPath -> last bound agent_session (e.g. agy:<id>)
	issueNotes       map[string]string         // serialNumber -> latest stage/blocked note
	repoIDToPath     map[string]string
	activeAutoFix    map[string]bool           // repoPath -> single-flight lock preventing concurrent auto-fix on same repo
	conflictSentAt   map[string]time.Time      // pairKey -> last time this peer sent a personal lark-cli conflict alert
	mentionFixAt     map[string]time.Time      // issueKey -> last auto-fix trigger time from Feishu @mention
	deliveredInbox   map[string]bool           // consumerKey|messageID -> already delivered to running Agent
	larkCLIListening bool
	onUpdate         UpdateHandler
	cancel           context.CancelFunc
}

type inFlightReview struct {
	fingerprint string
	reportID    string
	cancel      context.CancelFunc
}

func runnerFromConfig(cfg *config.Config) *ai.Runner {
	return ai.NewRunner(ai.Options{
		Provider:        cfg.AICLI,
		Fallback:        cfg.FallbackAgent,
		Model:           cfg.ReviewModel,
		ReasoningEffort: cfg.ReasoningEffort,
		BinOverrides:    cfg.AIBins,
		CustomAgents:    cfg.CustomAgents,
		TimeoutSec:      cfg.AITimeoutSec,
		MaxDiffChars:    cfg.MaxDiffChars,
	})
}

// New creates a new Agent from config.
func New(cfg *config.Config, cfgPath string) *Agent {
	conc := cfg.Concurrency
	if conc <= 0 {
		conc = 3
	}
	return &Agent{
		cfg:          cfg,
		cfgPath:      cfgPath,
		runner:       runnerFromConfig(cfg),
		yx:           yunxiao.NewClient(cfg.Yunxiao),
		sem:          make(chan struct{}, conc),
		httpClient:   &http.Client{Timeout: 15 * time.Second},
		lastFP:        make(map[string]string),
		pendingFP:     make(map[string]string),
		pendingSince:  make(map[string]time.Time),
		activeReviews: make(map[string]inFlightReview),
		repoSessions:  make(map[string]string),
		issueNotes:    make(map[string]string),
		repoIDToPath:   make(map[string]string),
		activeAutoFix:  make(map[string]bool),
		conflictSentAt: make(map[string]time.Time),
		mentionFixAt:   make(map[string]time.Time),
		deliveredInbox: make(map[string]bool),
		state: protocol.HubState{
			HubURL:    cfg.HubURL,
			Connected: false,
			Paused:    cfg.Paused,
		},
	}
}

// SetUpdateHandler registers a callback for UI (MyGo status bar) refresh and notifications.
func (a *Agent) SetUpdateHandler(fn UpdateHandler) {
	a.mu.Lock()
	a.onUpdate = fn
	a.mu.Unlock()
}

// Config returns a copy of current configuration.
func (a *Agent) Config() config.Config {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return *a.cfg
}

// State returns a snapshot of current known HubState including local logs and paused flag.
func (a *Agent) State() protocol.HubState {
	a.mu.RLock()
	defer a.mu.RUnlock()
	st := a.state
	st.Paused = a.cfg.Paused
	st.Logs = append([]string(nil), a.logs...)
	return st
}

// ResolvedAIProvider returns the active local AI CLI name.
func (a *Agent) ResolvedAIProvider() string {
	a.mu.RLock()
	r := a.runner
	a.mu.RUnlock()
	return r.ResolvedProvider()
}

// ConfigPath returns the config file path used by this agent.
func (a *Agent) ConfigPath() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.cfgPath == "" {
		return config.DefaultPath()
	}
	return a.cfgPath
}

// UpdatePolicy mutates processing policy fields safely and persists config.
func (a *Agent) UpdatePolicy(fn func(cfg *config.Config)) {
	a.mu.Lock()
	fn(a.cfg)
	a.runner = runnerFromConfig(a.cfg)
	if a.embeddedHub != nil {
		a.embeddedHub.SetFeishu(notify.NewFeishuClient(a.cfg.Feishu))
	}
	cfgCopy := *a.cfg
	cfgPath := a.cfgPath
	a.mu.Unlock()

	if cfgPath != "" {
		_ = config.Save(cfgPath, &cfgCopy)
	}
	a.notifyUI(nil)
}

// TestFeishu sends a verification card to the configured Feishu group (App Bot or Webhook).
func (a *Agent) TestFeishu(ctx context.Context) error {
	a.mu.RLock()
	fcfg := a.cfg.Feishu
	name := a.cfg.DisplayName
	a.mu.RUnlock()

	hasApp := strings.TrimSpace(fcfg.AppID) != "" && strings.TrimSpace(fcfg.AppSecret) != "" && strings.TrimSpace(fcfg.ChatID) != ""
	hasWebhook := strings.TrimSpace(fcfg.WebhookURL) != ""
	if !hasApp && !hasWebhook {
		return fmt.Errorf("尚未配置飞书机器人：请在 ~/.mesh-bot/config.json 填写 feishu_webhook.app_id/app_secret/chat_id 或 webhook_url")
	}
	fcfg.Enabled = true
	client := notify.NewFeishuClient(fcfg)
	if err := client.SendTestCard(ctx, name); err != nil {
		a.addLog("❌ 飞书群通知测试发送失败: %v", err)
		return err
	}
	a.addLog("✅ 已向飞书群发送测试卡片")
	return nil
}

// SetPaused pauses or resumes automatic commit/WIP detection.
func (a *Agent) SetPaused(paused bool) {
	a.mu.Lock()
	a.cfg.Paused = paused
	a.state.Paused = paused
	cfgCopy := *a.cfg
	cfgPath := a.cfgPath
	a.mu.Unlock()

	if cfgPath != "" {
		_ = config.Save(cfgPath, &cfgCopy)
	}
	if paused {
		a.addLog("⏸ 已暂停自动代码自检与 WIP 监听")
	} else {
		a.addLog("▶️ 已恢复自动代码自检与 WIP 监听")
	}
	a.notifyUI(nil)
}

// ClearLogs empties the in-memory activity log ring buffer.
func (a *Agent) ClearLogs() {
	a.mu.Lock()
	a.logs = nil
	a.mu.Unlock()
	a.notifyUI(nil)
}

func (a *Agent) addLog(format string, args ...any) {
	line := fmt.Sprintf("[%s] %s", time.Now().Format("15:04:05"), fmt.Sprintf(format, args...))
	log.Print(line)
	a.mu.Lock()
	a.logs = append([]string{line}, a.logs...)
	if len(a.logs) > maxLogLines {
		a.logs = a.logs[:maxLogLines]
	}
	a.mu.Unlock()
}

func (a *Agent) notifyUI(notif *protocol.Notification) {
	a.mu.RLock()
	st := a.state
	st.Paused = a.cfg.Paused
	st.Logs = append([]string(nil), a.logs...)
	cb := a.onUpdate
	a.mu.RUnlock()
	if cb != nil {
		cb(st, notif)
	}
}

// Start launches the optional embedded Hub, local control HTTP API, Hub SSE client, and repo watcher.
func (a *Agent) Start(parentCtx context.Context) error {
	ctx, cancel := context.WithCancel(parentCtx)
	a.mu.Lock()
	a.cancel = cancel
	cfg := *a.cfg
	a.mu.Unlock()

	if cfg.EmbedHub {
		h := hub.New()
		h.SetTeamSettings(protocol.TeamSettings{
			StageFilter:  a.StageFilter(),
			FeishuChatID: cfg.Feishu.ChatIDForStage(a.StageFilter()),
			StageChatMap: cfg.Feishu.StageChatMap,
			IssueThreads: cfg.Feishu.IssueThreads,
			MinVersion:   updater.Version,
		})
		if fc := notify.NewFeishuClient(cfg.Feishu); fc != nil {
			h.SetFeishu(fc)
			a.addLog("飞书群多人协调 Webhook 已启用（仅推送跨人冲突与需拍板事项）")
		}
		bound, err := h.Start(cfg.HubListenAddr)
		if err != nil {
			a.addLog("内嵌 Hub 启动失败 (%s): %v", cfg.HubListenAddr, err)
		} else {
			a.mu.Lock()
			a.embeddedHub = h
			a.mu.Unlock()
			a.addLog("内嵌 Hub 已启动: %s", bound)
			if err := discovery.StartBeacon(ctx, cfg.HubListenAddr, cfg.DisplayName); err != nil {
				a.addLog("局域网自动发现广播启动警告: %v", err)
			}
		}
	}

	if cfg.LocalAPIAddr != "" {
		if err := a.startLocalAPI(cfg.LocalAPIAddr); err != nil {
			a.addLog("本机控制 API 监听失败 (%s): %v", cfg.LocalAPIAddr, err)
		}
	}

	a.loadHistory()
	a.addLog("Bot 已就绪 (节点=%s, AI=%s, Hub=%s)", cfg.DisplayName, a.ResolvedAIProvider(), cfg.HubURL)
	a.refreshRepoIndex(ctx)
	go a.sseLoop(ctx)
	go a.watchLoop(ctx)
	if notify.HasLarkCLI() {
		go a.larkCLIListenerLoop(ctx)
	}
	return nil
}

// Stop shuts down the agent cleanly.
func (a *Agent) Stop() {
	a.mu.Lock()
	cancel := a.cancel
	srv := a.localServer
	eh := a.embeddedHub
	a.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer shutdownCancel()
	if srv != nil {
		_ = srv.Shutdown(shutdownCtx)
	}
	if eh != nil {
		_ = eh.Shutdown(shutdownCtx)
	}
}

// YunxiaoAvailable reports whether local `aliyun` CLI is installed.
func (a *Agent) YunxiaoAvailable() bool {
	return a.yx != nil && a.yx.Available()
}

// ListYunxiaoRepos fetches active Yunxiao Codeup repositories matched against local clones.
func (a *Agent) ListYunxiaoRepos(ctx context.Context, search string) ([]yunxiao.Repository, error) {
	if a.yx == nil {
		return nil, fmt.Errorf("云效客户端未初始化")
	}
	return a.yx.ListRepositories(ctx, search, 30)
}

// ListYunxiaoBranches fetches latest updated remote branches for a Yunxiao repository.
func (a *Agent) ListYunxiaoBranches(ctx context.Context, yxRepoID int64) ([]yunxiao.Branch, error) {
	if a.yx == nil {
		return nil, fmt.Errorf("云效客户端未初始化")
	}
	return a.yx.ListBranches(ctx, yxRepoID, 25)
}

// ListYunxiaoCommits fetches the latest N commits on a specific Yunxiao branch.
func (a *Agent) ListYunxiaoCommits(ctx context.Context, yxRepoID int64, branch string, count int) ([]yunxiao.CommitInfo, error) {
	if a.yx == nil {
		return nil, fmt.Errorf("云效客户端未初始化")
	}
	return a.yx.ListCommits(ctx, yxRepoID, branch, count)
}

// UserIdentity aggregates local Git identity and Yunxiao token identity for auto-matching task cards.
type UserIdentity struct {
	GitName       string `json:"git_name,omitempty"`
	GitEmail      string `json:"git_email,omitempty"`
	YunxiaoUserID string `json:"yunxiao_user_id,omitempty"`
	YunxiaoName   string `json:"yunxiao_name,omitempty"`
	YunxiaoEmail  string `json:"yunxiao_email,omitempty"`
}

// ResolveIdentity reads local git config user.name/email and Yunxiao CurrentUser.
func (a *Agent) ResolveIdentity(ctx context.Context) UserIdentity {
	gitName, gitEmail := gitops.LocalGitUser(ctx)
	id := UserIdentity{
		GitName:  gitName,
		GitEmail: gitEmail,
	}
	if a.yx != nil && a.yx.Available() {
		if u, err := a.yx.CurrentUser(ctx); err == nil && u != nil {
			id.YunxiaoUserID = u.ID
			id.YunxiaoName = u.Name
			id.YunxiaoEmail = u.Email
		}
	}
	return id
}

// StageFilter returns the active stage code/prefix used to filter Kanban Yunxiao issues.
func (a *Agent) StageFilter() string {
	a.mu.RLock()
	f := strings.TrimSpace(a.cfg.Yunxiao.StageFilter)
	a.mu.RUnlock()
	if f == "" {
		return "[MeshBot]"
	}
	return f
}

// StageFeishuChat returns the Feishu group chat_id mapped to the given (or active) project stage code.
func (a *Agent) StageFeishuChat(stage string) string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if strings.TrimSpace(stage) == "" {
		stage = a.cfg.Yunxiao.StageFilter
	}
	return a.cfg.Feishu.ChatIDForStage(stage)
}

// SetStageFeishuChat binds a Feishu group chat_id to a project stage code (e.g. "[汇付]" -> "oc_xxx"),
// enables personal lark-cli mode, persists locally, and broadcasts to the LAN Hub.
func (a *Agent) SetStageFeishuChat(stage, chatID string) {
	stage = strings.TrimSpace(stage)
	chatID = strings.TrimSpace(chatID)
	if stage == "" {
		stage = a.StageFilter()
	}
	a.mu.Lock()
	if a.cfg.Feishu.StageChatMap == nil {
		a.cfg.Feishu.StageChatMap = make(map[string]string)
	}
	if chatID != "" {
		a.cfg.Feishu.StageChatMap[stage] = chatID
		a.cfg.Feishu.ChatID = chatID
		a.cfg.Feishu.Enabled = true
		a.cfg.Feishu.UseLarkCLI = true
	} else {
		delete(a.cfg.Feishu.StageChatMap, stage)
	}
	cfgCopy := *a.cfg
	stageMapCopy := make(map[string]string, len(a.cfg.Feishu.StageChatMap))
	for k, v := range a.cfg.Feishu.StageChatMap {
		stageMapCopy[k] = v
	}
	cfgPath := a.cfgPath
	a.mu.Unlock()

	if cfgPath != "" {
		_ = config.Save(cfgPath, &cfgCopy)
	}
	a.addLog("💬 项目编号「%s」已绑定飞书群: %s", stage, chatID)
	go func() {
		_ = a.postJSON(context.Background(), a.hubURL()+"/api/v1/team-settings", protocol.TeamSettings{
			StageFilter:  stage,
			FeishuChatID: chatID,
			StageChatMap: stageMapCopy,
		})
	}()
	a.notifyUI(nil)
}

// LarkCLIListening reports whether the developer's personal lark-cli event listener is active.
func (a *Agent) LarkCLIListening() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.larkCLIListening
}

// SetStageFilter persists a new stage code/prefix for filtering Kanban Yunxiao issues.
func (a *Agent) SetStageFilter(filter string) {
	filter = strings.TrimSpace(filter)
	if filter == "" {
		filter = "[MeshBot]"
	}
	a.mu.Lock()
	a.cfg.Yunxiao.StageFilter = filter
	if a.yx != nil {
		a.yx.SetStageFilter(filter)
	}
	if mapped := a.cfg.Feishu.ChatIDForStage(filter); mapped != "" {
		a.cfg.Feishu.ChatID = mapped
	}
	stageMapCopy := make(map[string]string, len(a.cfg.Feishu.StageChatMap))
	for k, v := range a.cfg.Feishu.StageChatMap {
		stageMapCopy[k] = v
	}
	cfgCopy := *a.cfg
	cfgPath := a.cfgPath
	a.mu.Unlock()
	if cfgPath != "" {
		_ = config.Save(cfgPath, &cfgCopy)
	}
	a.addLog("🏷️ 当前阶段专属过滤编号已设为: %s", filter)
	// Broadcast to Hub so all connected colleagues sync to the same project stage code & Feishu group
	go func(f, chatID string, sm map[string]string) {
		_ = a.postJSON(context.Background(), a.hubURL()+"/api/v1/team-settings", protocol.TeamSettings{
			StageFilter:  f,
			FeishuChatID: strings.TrimSpace(chatID),
			StageChatMap: sm,
		})
	}(filter, cfgCopy.Feishu.ChatIDForStage(filter), stageMapCopy)
	a.notifyUI(nil)
}

// applyTeamSettings adopts shared non-secret team settings broadcast by the Hub
// (active project stage_filter and Feishu group chat_id) so newly connected colleagues
// immediately see the team's Kanban tasks and can send/listen via their own lark-cli agent.
func (a *Agent) applyTeamSettings(ts *protocol.TeamSettings) {
	if ts == nil {
		return
	}
	a.mu.Lock()
	changed := false
	if sf := strings.TrimSpace(ts.StageFilter); sf != "" && strings.TrimSpace(a.cfg.Yunxiao.StageFilter) != sf {
		a.cfg.Yunxiao.StageFilter = sf
		if a.yx != nil {
			a.yx.SetStageFilter(sf)
		}
		changed = true
	}
	if len(ts.StageChatMap) > 0 {
		if a.cfg.Feishu.StageChatMap == nil {
			a.cfg.Feishu.StageChatMap = make(map[string]string)
		}
		for k, v := range ts.StageChatMap {
			k, v = strings.TrimSpace(k), strings.TrimSpace(v)
			if k != "" && v != "" && a.cfg.Feishu.StageChatMap[k] != v {
				a.cfg.Feishu.StageChatMap[k] = v
				changed = true
			}
		}
	}
	if len(ts.IssueThreads) > 0 {
		if a.cfg.Feishu.IssueThreads == nil {
			a.cfg.Feishu.IssueThreads = make(map[string]string)
		}
		for k, v := range ts.IssueThreads {
			k, v = strings.TrimSpace(k), strings.TrimSpace(v)
			if k != "" && v != "" && a.cfg.Feishu.IssueThreads[k] != v {
				a.cfg.Feishu.IssueThreads[k] = v
				changed = true
			}
		}
	}
	effectiveChat := a.cfg.Feishu.ChatIDForStage(a.cfg.Yunxiao.StageFilter)
	if effectiveChat == "" {
		effectiveChat = strings.TrimSpace(ts.FeishuChatID)
	}
	if effectiveChat != "" && strings.TrimSpace(a.cfg.Feishu.ChatID) != effectiveChat {
		a.cfg.Feishu.ChatID = effectiveChat
		a.cfg.Feishu.Enabled = true
		a.cfg.Feishu.UseLarkCLI = true
		changed = true
	}
	cfgCopy := *a.cfg
	cfgPath := a.cfgPath
	a.mu.Unlock()

	if changed {
		if cfgPath != "" {
			_ = config.Save(cfgPath, &cfgCopy)
		}
		a.addLog("📡 已从内网 Hub 自动同步团队配置 (项目编号=%s, 飞书群=%s)", cfgCopy.Yunxiao.StageFilter, cfgCopy.Feishu.ChatID)
	}
}

// SearchStageYunxiaoWorkItems fetches ONLY Yunxiao workitems matching the active stage code/prefix.
func (a *Agent) SearchStageYunxiaoWorkItems(ctx context.Context, stageFilter string) ([]yunxiao.WorkItem, error) {
	if a.yx == nil {
		return nil, fmt.Errorf("云效客户端未初始化")
	}
	if strings.TrimSpace(stageFilter) == "" {
		stageFilter = a.StageFilter()
	}
	return a.yx.SearchStageWorkItems(ctx, stageFilter, 20)
}

// SearchMyYunxiaoWorkItems fetches Yunxiao Projex workitems assigned to the current user.
func (a *Agent) SearchMyYunxiaoWorkItems(ctx context.Context) ([]yunxiao.WorkItem, error) {
	if a.yx == nil {
		return nil, fmt.Errorf("云效客户端未初始化")
	}
	return a.yx.SearchMyWorkItems(ctx, 15)
}

// SearchYunxiaoWorkItems searches Yunxiao Projex issues (Req / Task / Bug).
func (a *Agent) SearchYunxiaoWorkItems(ctx context.Context, keyword string) ([]yunxiao.WorkItem, error) {
	if a.yx == nil {
		return nil, fmt.Errorf("云效客户端未初始化")
	}
	return a.yx.SearchWorkItems(ctx, keyword, 20)
}

// LinkIssueToRepo binds a Yunxiao work item to a watched local repository so its Kanban cards carry the issue badge.
func (a *Agent) LinkIssueToRepo(repoPath string, item yunxiao.WorkItem) error {
	a.mu.Lock()
	found := false
	for i := range a.cfg.Repos {
		if a.cfg.Repos[i].Path == repoPath || (repoPath == "" && a.cfg.Repos[i].IsEnabled()) {
			a.cfg.Repos[i].LinkedIssueID = item.ID
			a.cfg.Repos[i].LinkedIssueKey = item.SerialNumber
			a.cfg.Repos[i].LinkedIssueSubject = item.Subject
			a.cfg.Repos[i].LinkedIssueURL = item.WebURL
			a.cfg.Repos[i].LinkedIssueAssignee = item.AssignedTo.Name
			a.cfg.Repos[i].LinkedIssueStatus = item.Status.DisplayName
			if a.cfg.Repos[i].LinkedIssueStatus == "" {
				a.cfg.Repos[i].LinkedIssueStatus = item.Status.Name
			}
			a.cfg.Repos[i].LinkedIssueType = item.WorkitemType.Name
			if a.cfg.Repos[i].LinkedIssueType == "" {
				a.cfg.Repos[i].LinkedIssueType = item.CategoryID
			}
			a.cfg.Repos[i].LinkedIssueTypeID = item.WorkitemType.ID
			found = true
			break
		}
	}
	cfgCopy := *a.cfg
	cfgPath := a.cfgPath
	a.mu.Unlock()
	if !found {
		return fmt.Errorf("请先在「项目」Tab 添加至少一个监听项目")
	}
	if cfgPath != "" {
		_ = config.Save(cfgPath, &cfgCopy)
	}
	a.addLog("🔗 已关联云效工作项 %s (%s)", item.SerialNumber, item.Subject)
	a.notifyUI(nil)
	return nil
}

// UnlinkIssueFromRepo removes the linked Yunxiao work item from a watched repository (by path or issue key).
func (a *Agent) UnlinkIssueFromRepo(repoPathOrIssueKey string) error {
	a.mu.Lock()
	var unlinkedKey string
	for i := range a.cfg.Repos {
		r := &a.cfg.Repos[i]
		if repoPathOrIssueKey == "" || r.Path == repoPathOrIssueKey || r.LinkedIssueKey == repoPathOrIssueKey || r.LinkedIssueID == repoPathOrIssueKey {
			if r.LinkedIssueKey != "" {
				unlinkedKey = r.LinkedIssueKey
				r.LinkedIssueID = ""
				r.LinkedIssueKey = ""
				r.LinkedIssueSubject = ""
				r.LinkedIssueURL = ""
				r.LinkedIssueAssignee = ""
				r.LinkedIssueStatus = ""
				r.LinkedIssueType = ""
				r.LinkedIssueTypeID = ""
			}
		}
	}
	cfgCopy := *a.cfg
	cfgPath := a.cfgPath
	a.mu.Unlock()
	if unlinkedKey == "" {
		return fmt.Errorf("未找到已关联的工单 %s", repoPathOrIssueKey)
	}
	if cfgPath != "" {
		_ = config.Save(cfgPath, &cfgCopy)
	}
	a.addLog("🔓 已取消关联云效工作项 %s", unlinkedKey)
	a.notifyUI(nil)
	return nil
}

// CreateBotIssue creates a MeshBot-dedicated Yunxiao Task workitem, binds it to the repo,
// and optionally broadcasts a Feishu group card.
func (a *Agent) CreateBotIssue(ctx context.Context, repoPath, subject, description string, syncFeishu bool) (*yunxiao.WorkItem, error) {
	if a.yx == nil || !a.yx.Available() {
		return nil, fmt.Errorf("本机未检测到 aliyun devops CLI")
	}
	item, err := a.yx.CreateBotWorkItem(ctx, subject, description)
	if err != nil {
		return nil, err
	}
	_ = a.LinkIssueToRepo(repoPath, *item)

	if syncFeishu {
		a.mu.RLock()
		fcfg := a.cfg.Feishu
		actor := a.cfg.DisplayName
		repoName := ""
		for _, r := range a.cfg.Repos {
			if r.Path == repoPath || (repoPath == "" && r.IsEnabled()) {
				repoName = r.Name
				break
			}
		}
		a.mu.RUnlock()
		if fc := notify.NewFeishuClient(fcfg); fc != nil {
			statusLabel := item.Status.DisplayName
			if statusLabel == "" {
				statusLabel = "待处理"
			}
			if rootID, serr := fc.SendIssueStageCard(ctx, notify.IssueStageEvent{
				SerialNumber: item.SerialNumber,
				Subject:      item.Subject,
				WebURL:       item.WebURL,
				RepoName:     repoName,
				ActorName:    actor + " 的 Bot",
				Assignee:     item.AssignedTo.Name,
				NewStage:     statusLabel,
				Summary:      description,
				ThreadRootID: a.IssueThreadID(item.SerialNumber),
			}); serr == nil && rootID != "" {
				a.saveIssueThread(item.SerialNumber, rootID)
			}
		}
	}
	return item, nil
}

// UpdateIssueStage transitions a linked Yunxiao workitem's stage, posts an optional comment,
// updates the local Kanban card, and syncs a stage-update card to the Feishu group.
func (a *Agent) UpdateIssueStage(ctx context.Context, repoPath, workitemID, stage, summary string, syncFeishu bool) (map[string]any, error) {
	if a.yx == nil || !a.yx.Available() {
		return nil, fmt.Errorf("本机未检测到 aliyun devops CLI")
	}

	a.mu.RLock()
	var targetRepo *config.RepoConfig
	for i := range a.cfg.Repos {
		r := a.cfg.Repos[i]
		if (repoPath != "" && r.Path == repoPath) ||
			(workitemID != "" && (r.LinkedIssueID == workitemID || r.LinkedIssueKey == workitemID)) ||
			(repoPath == "" && workitemID == "" && r.IsEnabled() && r.LinkedIssueKey != "") {
			cp := r
			targetRepo = &cp
			break
		}
	}
	fcfg := a.cfg.Feishu
	actor := a.cfg.DisplayName
	a.mu.RUnlock()

	wiID := workitemID
	wiTypeID := ""
	prevStage := ""
	serial := ""
	subject := ""
	webURL := ""
	repoName := ""

	if targetRepo != nil {
		if wiID == "" {
			wiID = targetRepo.LinkedIssueID
		}
		wiTypeID = targetRepo.LinkedIssueTypeID
		prevStage = targetRepo.LinkedIssueStatus
		serial = targetRepo.LinkedIssueKey
		subject = targetRepo.LinkedIssueSubject
		webURL = targetRepo.LinkedIssueURL
		repoName = targetRepo.Name
	}

	// If we only have serialNumber (e.g. linked before LinkedIssueID was stored), resolve full WorkItem ID
	if wiID == "" || strings.Contains(wiID, "-") {
		if serial == "" && strings.Contains(wiID, "-") {
			serial = wiID
		}
		if items, err := a.yx.SearchWorkItems(ctx, "", 30); err == nil {
			for _, it := range items {
				if it.SerialNumber == serial {
					wiID = it.ID
					wiTypeID = it.WorkitemType.ID
					subject = it.Subject
					webURL = it.WebURL
					if prevStage == "" {
						prevStage = it.Status.DisplayName
					}
					break
				}
			}
		}
	}
	if wiID == "" {
		return nil, fmt.Errorf("未找到已关联的云效工单（请先调用 mesh_create_issue 或在看板关联工单）")
	}

	comment := ""
	if strings.TrimSpace(summary) != "" {
		comment = fmt.Sprintf("[MeshBot · %s] 阶段更新为「%s」：%s", actor, stage, strings.TrimSpace(summary))
	}
	matched, err := a.yx.UpdateWorkItemStage(ctx, wiID, wiTypeID, stage, comment)
	if err != nil {
		return nil, err
	}
	newStage := matched.DisplayName
	if newStage == "" {
		newStage = matched.Name
	}

	// Persist new stage to local repo config so Kanban updates immediately
	a.mu.Lock()
	if strings.TrimSpace(summary) != "" && serial != "" {
		a.issueNotes[serial] = strings.TrimSpace(summary)
	}
	for i := range a.cfg.Repos {
		if a.cfg.Repos[i].LinkedIssueID == wiID || (serial != "" && a.cfg.Repos[i].LinkedIssueKey == serial) {
			a.cfg.Repos[i].LinkedIssueID = wiID
			a.cfg.Repos[i].LinkedIssueTypeID = wiTypeID
			a.cfg.Repos[i].LinkedIssueStatus = newStage
		}
	}
	cfgCopy := *a.cfg
	cfgPath := a.cfgPath
	a.mu.Unlock()
	if cfgPath != "" {
		_ = config.Save(cfgPath, &cfgCopy)
	}

	a.addLog("🔄 工单 %s 阶段已流转: %s → %s", nonEmpty(serial, wiID), nonEmpty(prevStage, "未知"), newStage)
	a.notifyUI(nil)

	feishuSynced := false
	if syncFeishu {
		if fc := notify.NewFeishuClient(fcfg); fc != nil {
			key := nonEmpty(serial, wiID)
			if rootID, ferr := fc.SendIssueStageCard(ctx, notify.IssueStageEvent{
				SerialNumber: key,
				Subject:      subject,
				WebURL:       webURL,
				RepoName:     repoName,
				ActorName:    actor + " 的 Bot",
				PrevStage:    prevStage,
				NewStage:     newStage,
				Summary:      summary,
				ThreadRootID: a.IssueThreadID(key),
			}); ferr == nil {
				feishuSynced = true
				if rootID != "" {
					a.saveIssueThread(key, rootID)
				}
				a.addLog("📣 已在飞书群话题内同步阶段流转 (%s → %s)", key, newStage)
			}
		}
	}

	return map[string]any{
		"ok":            true,
		"workitem_id":   wiID,
		"serial_number": serial,
		"prev_stage":    prevStage,
		"new_stage":     newStage,
		"web_url":       webURL,
		"feishu_synced": feishuSynced,
	}, nil
}

// IssueNote returns the latest stage/blocked summary recorded for a Yunxiao issue key (e.g. UVUN-1901).
func (a *Agent) IssueNote(serial string) string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.issueNotes[serial]
}

// IssueThreadID returns the shared Feishu thread root message_id (om_xxx) for a task, if created.
func (a *Agent) IssueThreadID(serial string) string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.state.TeamSettings != nil && a.state.TeamSettings.IssueThreads != nil {
		if id := strings.TrimSpace(a.state.TeamSettings.IssueThreads[serial]); id != "" {
			return id
		}
	}
	if a.cfg.Feishu.IssueThreads != nil {
		return strings.TrimSpace(a.cfg.Feishu.IssueThreads[serial])
	}
	return ""
}

func (a *Agent) saveIssueThread(serial, msgID string) {
	if strings.TrimSpace(serial) == "" || strings.TrimSpace(msgID) == "" {
		return
	}
	a.mu.Lock()
	if a.state.TeamSettings == nil {
		a.state.TeamSettings = &protocol.TeamSettings{}
	}
	if a.state.TeamSettings.IssueThreads == nil {
		a.state.TeamSettings.IssueThreads = make(map[string]string)
	}
	a.state.TeamSettings.IssueThreads[serial] = msgID
	if a.cfg.Feishu.IssueThreads == nil {
		a.cfg.Feishu.IssueThreads = make(map[string]string)
	}
	a.cfg.Feishu.IssueThreads[serial] = msgID
	cfgCopy := *a.cfg
	cfgPath := a.cfgPath
	a.mu.Unlock()

	if cfgPath != "" {
		_ = config.Save(cfgPath, &cfgCopy)
	}
	go func(k, v string) {
		_ = a.postJSON(context.Background(), a.hubURL()+"/api/v1/team-settings", protocol.TeamSettings{
			IssueThreads: map[string]string{k: v},
		})
	}(serial, msgID)
}

// CreateTaskTopic opens a dedicated Feishu group thread for a task (1 task = 1 thread)
// and broadcasts the root message_id to all connected teammates via Hub.
func (a *Agent) CreateTaskTopic(ctx context.Context, serial, subject, webURL, assignee string) (string, error) {
	if existing := a.IssueThreadID(serial); existing != "" {
		return existing, nil
	}
	a.mu.RLock()
	fcfg := a.cfg.Feishu
	actor := a.cfg.DisplayName
	a.mu.RUnlock()

	fc := notify.NewFeishuClient(fcfg)
	if fc == nil {
		return "", fmt.Errorf("未配置飞书群（请在 config.json 配置 feishu_webhook.chat_id）")
	}
	rootID, err := fc.SendTaskTopicRoot(ctx, notify.IssueStageEvent{
		SerialNumber: serial,
		Subject:      subject,
		WebURL:       webURL,
		Assignee:     assignee,
		ActorName:    actor,
	})
	if err != nil {
		return "", err
	}
	if rootID != "" {
		a.saveIssueThread(serial, rootID)
	}
	a.addLog("💬 已在飞书群创建任务话题 %s（后续 AI 与相关人员均在话题内跟进）", serial)
	a.notifyUI(nil)
	return rootID, nil
}

// CreateYunxiaoMR opens a Yunxiao Codeup Merge Request (PR) targeting the dev branch and pauses (never auto-merges).
func (a *Agent) CreateYunxiaoMR(ctx context.Context, repoPath, targetBranch, title, description string) (*yunxiao.ChangeRequest, error) {
	if a.yx == nil || !a.yx.Available() {
		return nil, fmt.Errorf("本机未检测到 aliyun devops CLI")
	}

	a.mu.RLock()
	var targetRepo *config.RepoConfig
	for i := range a.cfg.Repos {
		r := a.cfg.Repos[i]
		if (repoPath != "" && r.Path == repoPath) || (repoPath == "" && r.IsEnabled()) {
			cp := r
			targetRepo = &cp
			break
		}
	}
	a.mu.RUnlock()
	if targetRepo == nil {
		return nil, fmt.Errorf("未找到匹配的监听仓库")
	}
	if targetRepo.YunxiaoRepoID <= 0 {
		return nil, fmt.Errorf("仓库 %s 缺少 yunxiao_repo_id，请先通过「从云效选择」关联仓库", targetRepo.Name)
	}

	st, err := gitops.InspectRepo(ctx, targetRepo.Path, targetRepo.RepoID, targetRepo.Name)
	if err != nil {
		return nil, fmt.Errorf("读取本地 Git 分支失败: %w", err)
	}
	if strings.TrimSpace(title) == "" {
		if targetRepo.LinkedIssueKey != "" {
			title = fmt.Sprintf("[%s] %s", targetRepo.LinkedIssueKey, nonEmpty(targetRepo.LinkedIssueSubject, st.CommitMessage))
		} else {
			title = nonEmpty(st.CommitMessage, fmt.Sprintf("Merge %s", st.Branch))
		}
	}
	if strings.TrimSpace(description) == "" {
		description = fmt.Sprintf("由 MeshBot 在自检通过后创建（源分支 `%s`，待人工确认合并）。", st.Branch)
	}

	cr, err := a.yx.CreateChangeRequest(ctx, targetRepo.YunxiaoRepoID, st.Branch, targetBranch, title, description, targetRepo.LinkedIssueID)
	if err != nil {
		return nil, err
	}
	if cr.WebURL == "" && targetRepo.WebURL() != "" && cr.LocalID > 0 {
		cr.WebURL = fmt.Sprintf("%s/change/%d", strings.TrimRight(targetRepo.WebURL(), "/"), cr.LocalID)
	}
	a.addLog("🔀 已创建云效 MR #%d (%s → %s)，等待人工合并: %s", cr.LocalID, cr.SourceBranch, cr.TargetBranch, cr.WebURL)
	// If this task has a Feishu topic thread, post the MR link directly inside the thread
	issueKey := targetRepo.LinkedIssueKey
	if issueKey == "" {
		issueKey = yunxiao.ExtractIssueKey(st.Branch, st.CommitMessage)
	}
	if threadID := a.IssueThreadID(issueKey); threadID != "" {
		a.mu.RLock()
		fcfg := a.cfg.Feishu
		actor := a.cfg.DisplayName
		a.mu.RUnlock()
		if fc := notify.NewFeishuClient(fcfg); fc != nil {
			mrMsg := fmt.Sprintf("🔀 **%s 的 Bot** 已创建云效 MR **#%d**（`%s` → `%s`），等待人工审核合并：\n%s",
				actor, cr.LocalID, cr.SourceBranch, cr.TargetBranch, cr.WebURL)
			go func(tid, msg string) {
				_ = fc.ReplyInThread(context.Background(), tid, msg)
			}(threadID, mrMsg)
		}
	}
	a.notifyUI(nil)
	return cr, nil
}

// AddYunxiaoRepo adds a matched local clone of a Yunxiao repository to watched repos,
// setting its Yunxiao name, ID, and WebURL before triggering the first scan.
func (a *Agent) AddYunxiaoRepo(ctx context.Context, yxRepo yunxiao.Repository) (*config.RepoConfig, error) {
	if yxRepo.LocalPath == "" {
		return nil, fmt.Errorf("项目 %s 尚未在本机克隆", yxRepo.Name)
	}
	return a.addRepoWithMeta(ctx, yxRepo.LocalPath, yxRepo.Name, yxRepo.ID, yxRepo.WebURL, true)
}

// AddRepo adds a local git repo to watch, installs post-commit hook, saves config, and triggers initial sync.
func (a *Agent) AddRepo(ctx context.Context, repoPath string, installHook bool) (*config.RepoConfig, error) {
	return a.addRepoWithMeta(ctx, repoPath, "", 0, "", installHook)
}

func (a *Agent) addRepoWithMeta(ctx context.Context, repoPath, overrideName string, yxRepoID int64, yxWebURL string, installHook bool) (*config.RepoConfig, error) {
	absPath, err := filepath.Abs(repoPath)
	if err != nil {
		return nil, err
	}
	repoID, repoName, err := gitops.DetectRepoID(ctx, absPath)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(overrideName) != "" {
		repoName = strings.TrimSpace(overrideName)
	}

	a.mu.Lock()
	for i := range a.cfg.Repos {
		if a.cfg.Repos[i].Path == absPath {
			if yxRepoID > 0 {
				a.cfg.Repos[i].YunxiaoRepoID = yxRepoID
			}
			if strings.TrimSpace(yxWebURL) != "" {
				a.cfg.Repos[i].YunxiaoWebURL = strings.TrimSpace(yxWebURL)
			}
			if strings.TrimSpace(overrideName) != "" {
				a.cfg.Repos[i].Name = strings.TrimSpace(overrideName)
			}
			cp := a.cfg.Repos[i]
			cfgCopy := *a.cfg
			cfgPath := a.cfgPath
			a.mu.Unlock()
			if cfgPath != "" {
				_ = config.Save(cfgPath, &cfgCopy)
			}
			a.notifyUI(nil)
			return &cp, nil
		}
	}
	rc := config.RepoConfig{
		Path:          absPath,
		RepoID:        repoID,
		Name:          repoName,
		YunxiaoRepoID: yxRepoID,
		YunxiaoWebURL: strings.TrimSpace(yxWebURL),
		Enabled:       config.BoolPtr(true),
	}
	if pc := config.LoadProjectFileConfig(absPath); pc != nil {
		if pc.RepoID != "" {
			rc.RepoID = pc.RepoID
			repoID = pc.RepoID
		}
		if pc.Name != "" && strings.TrimSpace(overrideName) == "" {
			rc.Name = pc.Name
		}
	}
	a.cfg.Repos = append(a.cfg.Repos, rc)
	a.repoIDToPath[repoID] = absPath
	localAddr := a.cfg.LocalAPIAddr
	cfgCopy := *a.cfg
	cfgPath := a.cfgPath
	a.mu.Unlock()

	if installHook && localAddr != "" {
		_ = gitops.InstallPostCommitHook(absPath, localAddr)
	}
	if cfgPath != "" {
		_ = config.Save(cfgPath, &cfgCopy)
	}

	a.addLog("已添加监听仓库: %s (%s)", rc.Name, repoID)
	go a.sendHeartbeat(ctx)
	go a.ScanAndPublishRepo(ctx, rc, true)
	return &rc, nil
}

// ToggleRepoEnabled toggles active monitoring for a single project without removing it.
func (a *Agent) ToggleRepoEnabled(repoPath string) {
	a.mu.Lock()
	var name string
	var nowEnabled bool
	for i := range a.cfg.Repos {
		if a.cfg.Repos[i].Path == repoPath {
			nowEnabled = !a.cfg.Repos[i].IsEnabled()
			a.cfg.Repos[i].Enabled = config.BoolPtr(nowEnabled)
			name = a.cfg.Repos[i].Name
			break
		}
	}
	cfgCopy := *a.cfg
	cfgPath := a.cfgPath
	a.mu.Unlock()

	if cfgPath != "" {
		_ = config.Save(cfgPath, &cfgCopy)
	}
	a.refreshRepoIndex(context.Background())
	if nowEnabled {
		a.addLog("▶️ 已启用项目监听: %s", name)
	} else {
		a.addLog("⏸ 已停用项目监听: %s", name)
	}
	go a.sendHeartbeat(context.Background())
	a.notifyUI(nil)
}

// RemoveRepo removes a watched repository by path.
func (a *Agent) RemoveRepo(repoPath string) {
	a.mu.Lock()
	var next []config.RepoConfig
	for _, r := range a.cfg.Repos {
		if r.Path != repoPath {
			next = append(next, r)
		}
	}
	a.cfg.Repos = next
	cfgCopy := *a.cfg
	cfgPath := a.cfgPath
	a.mu.Unlock()

	if cfgPath != "" {
		_ = config.Save(cfgPath, &cfgCopy)
	}
	a.addLog("已移除监听仓库: %s", repoPath)
	go a.sendHeartbeat(context.Background())
}

// ImportFromKoklam imports AI CLI, model/effort, binary paths, and optionally repos from ~/.koklam-pr-bot/config.json.
func (a *Agent) ImportFromKoklam(ctx context.Context, includeRepos bool) (*config.KoklamImportResult, error) {
	a.mu.Lock()
	res, err := config.ImportFromKoklamBot(a.cfg, "", includeRepos)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	a.runner = runnerFromConfig(a.cfg)
	cfgCopy := *a.cfg
	cfgPath := a.cfgPath
	localAddr := a.cfg.LocalAPIAddr
	a.mu.Unlock()

	if cfgPath != "" {
		_ = config.Save(cfgPath, &cfgCopy)
	}
	if includeRepos && localAddr != "" {
		for _, r := range cfgCopy.Repos {
			_ = gitops.InstallPostCommitHook(r.Path, localAddr)
		}
	}
	a.refreshRepoIndex(ctx)
	a.addLog("📥 已从 koklam-pr-bot 导入配置: AI=%s, Model=%s, 新增仓库=%d", res.AIProvider, res.ReviewModel, len(res.ImportedRepos))
	go a.sendHeartbeat(ctx)
	a.notifyUI(&protocol.Notification{
		ID:        newID("notif"),
		Level:     "info",
		Title:     "📥 已同步 koklam-pr-bot 配置",
		Subtitle:  fmt.Sprintf("AI: %s · Model: %s", res.AIProvider, res.ReviewModel),
		Body:      fmt.Sprintf("导入 %d 个二进制路径、%d 个本地仓库", len(res.ImportedBins), len(res.ImportedRepos)),
		CreatedAt: time.Now().UTC(),
	})
	return res, nil
}

// SetAICLI updates the configured AI CLI provider and saves config.
func (a *Agent) SetAICLI(provider string) {
	a.mu.Lock()
	a.cfg.AICLI = provider
	a.runner = runnerFromConfig(a.cfg)
	cfgCopy := *a.cfg
	cfgPath := a.cfgPath
	a.mu.Unlock()

	if cfgPath != "" {
		_ = config.Save(cfgPath, &cfgCopy)
	}
	a.addLog("已切换本地 AI CLI: %s (实际解析: %s)", provider, a.ResolvedAIProvider())
	go a.sendHeartbeat(context.Background())
	a.notifyUI(nil)
}

// TriggerAllReviews forces a fresh scan, self-review, and cross-peer conflict broadcast on all watched repos.
func (a *Agent) TriggerAllReviews(ctx context.Context) {
	a.mu.RLock()
	repos := append([]config.RepoConfig(nil), a.cfg.Repos...)
	a.mu.RUnlock()

	a.addLog("手动触发全量自检与跨人冲突检测（%d 个仓库）", len(repos))
	for _, r := range repos {
		if !r.IsEnabled() {
			continue
		}
		go a.ScanAndPublishRepo(ctx, r, true)
	}
}

// TriggerCheckAll asks Hub to re-broadcast all latest snapshots across peers.
func (a *Agent) TriggerCheckAll(ctx context.Context) error {
	hubURL := a.hubURL()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, hubURL+"/api/v1/check-all", nil)
	if err != nil {
		return err
	}
	resp, err := a.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// ScanAndPublishRepo inspects a local repo, publishes its ChangeSnapshot to Hub, runs
// local self-review (Developer A's Bot), and runs offline fallback conflict checks if needed.
func (a *Agent) ScanAndPublishRepo(ctx context.Context, rc config.RepoConfig, force bool) {
	if !rc.IsEnabled() && !force {
		return
	}

	a.mu.RLock()
	paused := a.cfg.Paused
	ignoreBranches := append([]string(nil), a.cfg.IgnoreBranchPrefixes...)
	ignoreGlobs := append([]string(nil), a.cfg.IgnoreFileGlobs...)
	wipDebounce := time.Duration(a.cfg.WIPDebounceSec) * time.Second
	autoSelfReview := a.cfg.AutoSelfReview
	a.mu.RUnlock()
	if paused && !force {
		return
	}

	// Merge per-project config overrides and optional <repo>/.mesh-bot.json
	if rc.AutoSelfReview != nil {
		autoSelfReview = *rc.AutoSelfReview
	}
	ignoreBranches = append(ignoreBranches, rc.IgnoreBranchPrefixes...)
	ignoreGlobs = append(ignoreGlobs, rc.IgnoreFileGlobs...)
	if pc := config.LoadProjectFileConfig(rc.Path); pc != nil {
		ignoreBranches = append(ignoreBranches, pc.IgnoreBranchPrefixes...)
		ignoreGlobs = append(ignoreGlobs, pc.IgnoreFileGlobs...)
		if pc.RepoID != "" && rc.RepoID == "" {
			rc.RepoID = pc.RepoID
		}
	}

	state, err := gitops.InspectRepo(ctx, rc.Path, rc.RepoID, rc.Name)
	if err != nil {
		a.addLog("扫描仓库 %s 失败: %v", rc.Path, err)
		return
	}

	if !force && isIgnoredBranch(state.Branch, ignoreBranches) {
		return
	}
	if !force && len(state.ChangedFiles) > 0 && allFilesIgnored(state.ChangedFiles, ignoreGlobs) {
		return
	}

	a.mu.Lock()
	a.repoIDToPath[state.RepoID] = state.RepoPath
	prevFP := a.lastFP[state.RepoPath]
	if !force && prevFP == state.Fingerprint {
		delete(a.pendingFP, state.RepoPath)
		delete(a.pendingSince, state.RepoPath)
		a.mu.Unlock()
		return
	}
	// Debounce uncommitted WIP edits so rapid typing/saving does not spam AI
	if !force && state.IsDirty && wipDebounce > 0 {
		if a.pendingFP[state.RepoPath] != state.Fingerprint {
			a.pendingFP[state.RepoPath] = state.Fingerprint
			a.pendingSince[state.RepoPath] = time.Now()
			a.mu.Unlock()
			return
		}
		if time.Since(a.pendingSince[state.RepoPath]) < wipDebounce {
			a.mu.Unlock()
			return
		}
	}
	delete(a.pendingFP, state.RepoPath)
	delete(a.pendingSince, state.RepoPath)
	a.lastFP[state.RepoPath] = state.Fingerprint
	peerID := a.cfg.PeerID
	displayName := a.cfg.DisplayName
	boundSession := a.repoSessions[state.RepoPath]
	a.mu.Unlock()

	snap := protocol.ChangeSnapshot{
		SnapshotID:    newID("snap"),
		PeerID:        peerID,
		DisplayName:   displayName,
		RepoID:        state.RepoID,
		RepoName:      state.RepoName,
		Branch:        state.Branch,
		BaseCommit:    state.BaseCommit,
		HeadCommit:    state.HeadCommit,
		IsWIP:         state.IsDirty,
		CommitMessage: state.CommitMessage,
		AgentSession:  boundSession,
		ChangedFiles:  state.ChangedFiles,
		RecentCommits: state.RecentCommits,
		Diff:          state.Diff,
		Fingerprint:   state.Fingerprint,
		CreatedAt:     time.Now().UTC(),
	}

	a.addLog("检测到变更 %s @ %s (%d 文件, WIP=%v)，开始广播与自检", state.RepoName, state.Branch, len(state.ChangedFiles), state.IsDirty)
	a.sendHeartbeat(ctx)

	pubResp, err := a.publishSnapshot(ctx, snap)
	if err != nil {
		a.addLog("广播快照到 Hub 失败: %v", err)
	} else if pubResp.NotifiedPeers > 0 {
		a.addLog("已通知 %d 位在线队友的护盘 Bot 对比冲突", pubResp.NotifiedPeers)
	}

	if (force || autoSelfReview) && strings.TrimSpace(snap.Diff) != "" {
		go a.runSelfReview(ctx, state.RepoPath, snap)
	}

	if pubResp != nil {
		for _, offlineSnap := range pubResp.OfflineSnapshots {
			go a.runOfflineFallbackCheck(ctx, state, snap, offlineSnap)
		}
	}
}

func (a *Agent) runSelfReview(ctx context.Context, repoPath string, snap protocol.ChangeSnapshot) {
	// Single-flight deduplication per repo: avoid stacking duplicate reviews on the same repo.
	a.mu.Lock()
	if cur, exists := a.activeReviews[snap.RepoID]; exists {
		if cur.fingerprint == snap.Fingerprint {
			a.mu.Unlock()
			a.addLog("⏭ 仓库 %s 已有相同改动的自检正在运行，跳过重复启动", snap.RepoName)
			return
		}
		// Newer code arrived: cancel the superseded review
		cur.cancel()
		delete(a.activeReviews, snap.RepoID)
	}
	revCtx, revCancel := context.WithCancel(ctx)
	reportID := newID("rev")
	a.activeReviews[snap.RepoID] = inFlightReview{
		fingerprint: snap.Fingerprint,
		reportID:    reportID,
		cancel:      revCancel,
	}
	a.mu.Unlock()

	defer func() {
		revCancel()
		a.mu.Lock()
		if cur, ok := a.activeReviews[snap.RepoID]; ok && cur.reportID == reportID {
			delete(a.activeReviews, snap.RepoID)
		}
		a.mu.Unlock()
	}()

	a.sem <- struct{}{}
	defer func() { <-a.sem }()

	start := time.Now()
	prov := a.ResolvedAIProvider()

	var linkedIssue *protocol.LinkedIssue
	a.mu.RLock()
	for _, r := range a.cfg.Repos {
		if r.Path == repoPath && r.LinkedIssueKey != "" {
			linkedIssue = &protocol.LinkedIssue{
				SerialNumber: r.LinkedIssueKey,
				Subject:      r.LinkedIssueSubject,
				WebURL:       r.LinkedIssueURL,
				Assignee:     r.LinkedIssueAssignee,
				Status:       r.LinkedIssueStatus,
				Type:         r.LinkedIssueType,
			}
			break
		}
	}
	a.mu.RUnlock()
	if linkedIssue == nil {
		if key := yunxiao.ExtractIssueKey(snap.Branch, snap.CommitMessage); key != "" {
			linkedIssue = &protocol.LinkedIssue{SerialNumber: key}
		}
	}

	running := protocol.ReviewReport{
		ReportID:      reportID,
		SnapshotID:    snap.SnapshotID,
		PeerID:        snap.PeerID,
		DisplayName:   snap.DisplayName,
		RepoID:        snap.RepoID,
		RepoName:      snap.RepoName,
		Branch:        snap.Branch,
		HeadCommit:    snap.HeadCommit,
		IsWIP:         snap.IsWIP,
		AgentSession:  snap.AgentSession,
		LinkedIssue:   linkedIssue,
		RecentCommits: snap.RecentCommits,
		Status:        protocol.ReviewRunning,
		Stage:       fmt.Sprintf("调用 %s 审查中...", prov),
		Summary:     fmt.Sprintf("%s 的 Bot (%s) 正在审查 %d 个改动文件...", snap.DisplayName, prov, len(snap.ChangedFiles)),
		Provider:    prov,
		CreatedAt:   time.Now().UTC(),
	}
	_ = a.postJSON(ctx, a.hubURL()+"/api/v1/reviews", running)

	a.mu.RLock()
	runner := a.runner
	a.mu.RUnlock()

	var (
		lineMu   sync.Mutex
		live     []string
		lastPush time.Time
	)
	onLine := func(line string) {
		lineMu.Lock()
		live = appendLiveLine(live, line, 6)
		shouldPush := time.Since(lastPush) >= 800*time.Millisecond
		var snapshot []string
		if shouldPush {
			lastPush = time.Now()
			snapshot = append([]string(nil), live...)
		}
		lineMu.Unlock()
		if shouldPush {
			upd := running
			upd.LiveLines = snapshot
			_ = a.postJSON(revCtx, a.hubURL()+"/api/v1/reviews", upd)
		}
	}

	if snap.TeamContext == "" {
		ik := ""
		if running.LinkedIssue != nil {
			ik = running.LinkedIssue.SerialNumber
		}
		snap.TeamContext = a.buildReviewTeamContext(ik)
	}
	res, usedProv, err := runner.SelfReview(revCtx, repoPath, snap, onLine)
	if revCtx.Err() != nil && ctx.Err() == nil {
		// Superseded by a newer commit/scan; mark clean/canceled so it leaves Running state
		superseded := running
		superseded.Status = protocol.ReviewPass
		superseded.Stage = "已被新提交替代"
		superseded.Summary = "已被更新的代码改动替代"
		superseded.DurationMs = time.Since(start).Milliseconds()
		_ = a.postJSON(ctx, a.hubURL()+"/api/v1/reviews", superseded)
		return
	}
	final := running
	final.Provider = usedProv
	final.DurationMs = time.Since(start).Milliseconds()
	final.Stage = "已完成"
	if err != nil {
		final.Status = protocol.ReviewError
		final.Summary = fmt.Sprintf("自检失败: %v", err)
		a.addLog("❌ 自检失败 %s @ %s: %v", snap.RepoName, snap.Branch, err)
	} else {
		final.Status = res.Status
		final.Summary = res.Summary
		final.Findings = res.Findings
		final.FixPrompt = res.FixPrompt
		a.addLog("🤖 自检完成 %s @ %s [%s] (耗时 %.1fs): %s", snap.RepoName, snap.Branch, final.Status, float64(final.DurationMs)/1000, final.Summary)
	}
	_ = a.postJSON(ctx, a.hubURL()+"/api/v1/reviews", final)

	// Automatically post review comment onto the linked Yunxiao workitem (if any)
	if a.yx != nil && a.yx.Available() {
		a.mu.RLock()
		var wiID string
		for _, r := range a.cfg.Repos {
			if r.Path == repoPath && r.LinkedIssueID != "" {
				wiID = r.LinkedIssueID
				break
			}
		}
		a.mu.RUnlock()
		if wiID != "" {
			var cb strings.Builder
			fmt.Fprintf(&cb, "[MeshBot · %s (%s)] 分支 `%s` 审查结论：**%s**\n\n摘要：%s",
				snap.DisplayName, usedProv, snap.Branch, final.Status, final.Summary)
			for i, f := range final.Findings {
				if i >= 5 {
					break
				}
				fmt.Fprintf(&cb, "\n- [%s] `%s:%d` %s — %s", f.Severity, f.File, f.Line, f.Title, f.Detail)
			}
			go func(id, body string) {
				if cerr := a.yx.AddWorkItemComment(context.Background(), id, body); cerr == nil {
					a.addLog("💬 已将审查结果评论写入云效工单")
				}
			}(wiID, cb.String())
		}
	}

	switch final.Status {
	case protocol.ReviewIssues:
		a.notifyUI(&protocol.Notification{
			ID:        newID("notif"),
			Level:     "error",
			Title:     fmt.Sprintf("🔧 自检发现需修复问题 [%s]", snap.RepoName),
			Subtitle:  fmt.Sprintf("%s · %d 项问题 (%s)", snap.Branch, len(final.Findings), usedProv),
			Body:      final.Summary,
			CreatedAt: time.Now().UTC(),
		})
		a.mu.RLock()
		autoFixOn := a.cfg.AutoFix
		a.mu.RUnlock()
		if autoFixOn && final.PeerID == a.cfg.PeerID {
			go a.runAutoFixLoop(ctx, repoPath, final)
		}
	case protocol.ReviewNeedsDecision:
		a.notifyUI(&protocol.Notification{
			ID:        newID("notif"),
			Level:     "warn",
			Title:     fmt.Sprintf("🤔 自检需确认/拍板 [%s]", snap.RepoName),
			Subtitle:  fmt.Sprintf("%s · 涉及契约或业务取舍", snap.Branch),
			Body:      final.Summary,
			CreatedAt: time.Now().UTC(),
		})
	case protocol.ReviewWarn:
		a.notifyUI(&protocol.Notification{
			ID:        newID("notif"),
			Level:     "warn",
			Title:     fmt.Sprintf("💡 自检有优化建议 [%s]", snap.RepoName),
			Subtitle:  fmt.Sprintf("%s · %d 条建议", snap.Branch, len(final.Findings)),
			Body:      final.Summary,
			CreatedAt: time.Now().UTC(),
		})
	}
}

// TriggerAutoFix manually starts the auto-fix + re-review loop for a local review report.
func (a *Agent) TriggerAutoFix(ctx context.Context, reportID string) error {
	a.mu.RLock()
	var target *protocol.ReviewReport
	for i := range a.state.Reviews {
		if a.state.Reviews[i].ReportID == reportID {
			cp := a.state.Reviews[i]
			target = &cp
			break
		}
	}
	if target == nil {
		a.mu.RUnlock()
		return fmt.Errorf("未找到该自检记录")
	}
	localPath := a.repoIDToPath[target.RepoID]
	if localPath == "" {
		for _, r := range a.cfg.Repos {
			if r.Name == target.RepoName {
				localPath = r.Path
				break
			}
		}
	}
	a.mu.RUnlock()
	if localPath == "" {
		return fmt.Errorf("未找到仓库 %s 的本机路径", target.RepoName)
	}
	go a.runAutoFixLoop(ctx, localPath, *target)
	return nil
}

// runAutoFixLoop runs up to MaxFixRounds of (AI workspace-write fix -> re-inspect -> AI self-review)
// until PASS or NEEDS_DECISION, mirroring koklam-pr-bot's closed-loop review/fix workflow.
func (a *Agent) runAutoFixLoop(ctx context.Context, repoPath string, initial protocol.ReviewReport) {
	cleanPath := filepath.Clean(repoPath)
	a.mu.Lock()
	if a.activeAutoFix[cleanPath] {
		a.mu.Unlock()
		a.addLog("⏭️ 仓库 %s 已有自动修复正在运行，跳过重复触发（防止并发改写冲突）", initial.RepoName)
		return
	}
	a.activeAutoFix[cleanPath] = true
	maxRounds := a.cfg.MaxFixRounds
	runner := a.runner
	selfID := a.cfg.PeerID
	selfName := a.cfg.DisplayName
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.activeAutoFix, cleanPath)
		a.mu.Unlock()
	}()
	if maxRounds <= 0 {
		maxRounds = 3
	}

	curReport := initial
	for round := 1; round <= maxRounds; round++ {
		fixReportID := newID("fix")
		start := time.Now()
		prov := runner.ResolvedProvider()
		a.addLog("🔧 开始自动修复循环 %s (第 %d/%d 轮, %s)...", curReport.RepoName, round, maxRounds, prov)

		running := protocol.ReviewReport{
			ReportID:    fixReportID,
			SnapshotID:  curReport.SnapshotID,
			PeerID:      selfID,
			DisplayName: selfName,
			RepoID:      curReport.RepoID,
			RepoName:    curReport.RepoName,
			Branch:      curReport.Branch,
			LinkedIssue: curReport.LinkedIssue,
			Status:      protocol.ReviewRunning,
			Stage:       fmt.Sprintf("自动修复第 %d/%d 轮 (%s)...", round, maxRounds, prov),
			Summary:     fmt.Sprintf("正在原地修复 %s 的自检问题（第 %d/%d 轮）...", curReport.RepoName, round, maxRounds),
			Provider:    prov,
			CreatedAt:   time.Now().UTC(),
		}
		_ = a.postJSON(ctx, a.hubURL()+"/api/v1/reviews", running)

		var (
			lineMu   sync.Mutex
			live     []string
			lastPush time.Time
		)
		onLine := func(line string) {
			lineMu.Lock()
			live = appendLiveLine(live, line, 6)
			shouldPush := time.Since(lastPush) >= 800*time.Millisecond
			var snap []string
			if shouldPush {
				lastPush = time.Now()
				snap = append([]string(nil), live...)
			}
			lineMu.Unlock()
			if shouldPush {
				upd := running
				upd.LiveLines = snap
				_ = a.postJSON(ctx, a.hubURL()+"/api/v1/reviews", upd)
			}
		}

		_, usedProv, err := runner.AutoFix(ctx, repoPath, curReport, round, maxRounds, onLine)
		if err != nil {
			fail := running
			fail.Status = protocol.ReviewError
			fail.Stage = fmt.Sprintf("第 %d 轮修复失败", round)
			fail.Summary = fmt.Sprintf("自动修复失败: %v", err)
			fail.DurationMs = time.Since(start).Milliseconds()
			_ = a.postJSON(ctx, a.hubURL()+"/api/v1/reviews", fail)
			a.addLog("❌ 自动修复第 %d 轮失败: %v", round, err)
			return
		}

		// Re-inspect & re-review after local fix
		running.Stage = fmt.Sprintf("第 %d/%d 轮修复完成，正在复检...", round, maxRounds)
		_ = a.postJSON(ctx, a.hubURL()+"/api/v1/reviews", running)

		newState, err := gitops.InspectRepo(ctx, repoPath, curReport.RepoID, curReport.RepoName)
		if err != nil {
			return
		}
		newSnap := protocol.ChangeSnapshot{
			SnapshotID:    newID("snap"),
			PeerID:        selfID,
			DisplayName:   selfName,
			RepoID:        newState.RepoID,
			RepoName:      newState.RepoName,
			Branch:        newState.Branch,
			BaseCommit:    newState.BaseCommit,
			HeadCommit:    newState.HeadCommit,
			IsWIP:         newState.IsDirty,
			CommitMessage: newState.CommitMessage,
			ChangedFiles:  newState.ChangedFiles,
			Diff:          newState.Diff,
			Fingerprint:   newState.Fingerprint,
			CreatedAt:     time.Now().UTC(),
		}

		if newSnap.TeamContext == "" && curReport.LinkedIssue != nil {
			newSnap.TeamContext = a.buildReviewTeamContext(curReport.LinkedIssue.SerialNumber)
		}
		revRes, revProv, revErr := runner.SelfReview(ctx, repoPath, newSnap, onLine)
		final := running
		final.Provider = emptyOrStr(revProv, usedProv)
		final.DurationMs = time.Since(start).Milliseconds()
		final.Stage = fmt.Sprintf("第 %d/%d 轮复检完成", round, maxRounds)
		if revErr != nil {
			final.Status = protocol.ReviewError
			final.Summary = fmt.Sprintf("复检失败: %v", revErr)
			_ = a.postJSON(ctx, a.hubURL()+"/api/v1/reviews", final)
			return
		}
		final.Status = revRes.Status
		final.Summary = fmt.Sprintf("[修复第%d轮] %s", round, revRes.Summary)
		final.Findings = revRes.Findings
		final.FixPrompt = revRes.FixPrompt
		_ = a.postJSON(ctx, a.hubURL()+"/api/v1/reviews", final)

		if final.Status == protocol.ReviewPass || final.Status == protocol.ReviewWarn {
			a.addLog("✅ 自动修复闭环通过 %s（共 %d 轮）", curReport.RepoName, round)
			a.notifyUI(&protocol.Notification{
				ID:        newID("notif"),
				Level:     "info",
				Title:     fmt.Sprintf("✅ 自动修复已通过 [%s]", curReport.RepoName),
				Subtitle:  fmt.Sprintf("共执行 %d 轮修复复检", round),
				Body:      revRes.Summary,
				CreatedAt: time.Now().UTC(),
			})
			return
		}
		if final.Status == protocol.ReviewNeedsDecision {
			a.addLog("🤔 自动修复第 %d 轮遇到需拍板事项，已停止循环", round)
			return
		}
		curReport = final
	}
	a.addLog("⚠️ 已达到最大自动修复轮次 (%d 轮)，请人工介入处理 %s", maxRounds, curReport.RepoName)
}

func emptyOrStr(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func (a *Agent) handleIncomingSnapshot(ctx context.Context, incoming protocol.ChangeSnapshot) {
	a.mu.RLock()
	selfID := a.cfg.PeerID
	selfName := a.cfg.DisplayName
	localPath, ok := a.repoIDToPath[incoming.RepoID]
	runner := a.runner
	autoGuard := a.cfg.AutoGuardCheck
	autoSemantic := a.cfg.AutoSemanticCheck
	var matchedRepo *config.RepoConfig
	for i := range a.cfg.Repos {
		if a.cfg.Repos[i].Path == localPath {
			r := a.cfg.Repos[i]
			matchedRepo = &r
			break
		}
	}
	a.mu.RUnlock()

	if matchedRepo != nil {
		if !matchedRepo.IsEnabled() {
			return
		}
		if matchedRepo.AutoGuardCheck != nil {
			autoGuard = *matchedRepo.AutoGuardCheck
		}
		if matchedRepo.AutoSemanticCheck != nil {
			autoSemantic = *matchedRepo.AutoSemanticCheck
		}
	}
	if !autoGuard || incoming.PeerID == selfID || !ok || localPath == "" {
		return
	}

	a.sem <- struct{}{}
	defer func() { <-a.sem }()

	localState, err := gitops.InspectRepo(ctx, localPath, incoming.RepoID, "")
	if err != nil {
		a.addLog("护盘扫描本地仓库 %s 失败: %v", localPath, err)
		return
	}

	// Skip completely when both developers are on identical code (same fingerprint or same commit with no dual WIP)
	if (incoming.Fingerprint != "" && incoming.Fingerprint == localState.Fingerprint) ||
		(incoming.HeadCommit != "" && incoming.HeadCommit == localState.HeadCommit && (!incoming.IsWIP || !localState.IsDirty)) {
		a.addLog("⏭ 与 %s (%s) 代码一致，跳过重复冲突检测", incoming.DisplayName, incoming.Branch)
		return
	}

	reportID := newID("conf")
	start := time.Now()
	prov := runner.ResolvedProvider()

	running := protocol.ConflictReport{
		ReportID:         reportID,
		SourcePeerID:     incoming.PeerID,
		SourceName:       incoming.DisplayName,
		SourceBranch:     incoming.Branch,
		SourceSnapshotID: incoming.SnapshotID,
		TargetPeerID:     selfID,
		TargetName:       selfName,
		TargetBranch:     localState.Branch,
		CheckerPeerID:    selfID,
		RepoID:           incoming.RepoID,
		RepoName:         localState.RepoName,
		Status:           protocol.ConflictRunning,
		Stage:            "L1 零侵入文本预检中...",
		Summary:          fmt.Sprintf("%s 的 Bot 正在对比 %s 的改动...", selfName, incoming.DisplayName),
		Provider:         prov,
		CreatedAt:        time.Now().UTC(),
	}
	_ = a.postJSON(ctx, a.hubURL()+"/api/v1/conflicts", running)

	// L1: Zero-pollution textual conflict detection
	textConflicts, textErr := gitops.CheckTextConflicts(ctx, localPath, localState, incoming)

	// L2: AI semantic / interface conflict detection (respects auto_semantic_check)
	var semRes *ai.SemanticConflictResult
	var usedProv string
	var semErr error
	if autoSemantic && strings.TrimSpace(localState.Diff) != "" && strings.TrimSpace(incoming.Diff) != "" {
		running.Stage = fmt.Sprintf("调用 %s 进行 L2 语义冲突分析...", prov)
		_ = a.postJSON(ctx, a.hubURL()+"/api/v1/conflicts", running)
		var (
			cLineMu   sync.Mutex
			cLive     []string
			cLastPush time.Time
		)
		onConflictLine := func(line string) {
			cLineMu.Lock()
			cLive = appendLiveLine(cLive, line, 6)
			shouldPush := time.Since(cLastPush) >= 800*time.Millisecond
			var snapshot []string
			if shouldPush {
				cLastPush = time.Now()
				snapshot = append([]string(nil), cLive...)
			}
			cLineMu.Unlock()
			if shouldPush {
				upd := running
				upd.LiveLines = snapshot
				_ = a.postJSON(ctx, a.hubURL()+"/api/v1/conflicts", upd)
			}
		}
		semRes, usedProv, semErr = runner.CheckSemanticConflict(
			ctx, localPath, incoming, localState.Branch, localState.Diff, localState.ChangedFiles, textConflicts, onConflictLine,
		)
	}

	final := running
	final.DurationMs = time.Since(start).Milliseconds()
	final.Stage = "已完成"
	if usedProv != "" {
		final.Provider = usedProv
	}
	final.TextConflicts = textConflicts
	if semRes != nil {
		final.SemanticConflicts = semRes.Conflicts
		final.FixPrompt = semRes.FixPrompt
	}

	hasText := len(textConflicts) > 0
	hasSem := semRes != nil && semRes.HasConflict

	switch {
	case hasText && hasSem:
		final.Status = protocol.ConflictBoth
		final.Summary = fmt.Sprintf("检测到 %d 处文本冲突 + %d 处语义冲突：%s", len(textConflicts), len(semRes.Conflicts), semRes.Summary)
	case hasText:
		final.Status = protocol.ConflictText
		final.Summary = fmt.Sprintf("检测到 %d 处文本合并冲突（%s）", len(textConflicts), textConflicts[0].File)
		if final.FixPrompt == "" {
			final.FixPrompt = fmt.Sprintf("同事 %s 在分支 %s 修改了 %s，与我本地分支 %s 存在文本冲突，请帮我分析冲突并给出合并方案。",
				incoming.DisplayName, incoming.Branch, textConflicts[0].File, localState.Branch)
		}
	case hasSem:
		final.Status = protocol.ConflictSemantic
		final.Summary = semRes.Summary
	case textErr != nil && semErr != nil:
		final.Status = protocol.ConflictError
		final.Summary = fmt.Sprintf("冲突检测失败: %v / %v", textErr, semErr)
	default:
		final.Status = protocol.ConflictClean
		final.Summary = fmt.Sprintf("与 %s (%s) 对比无冲突", incoming.DisplayName, incoming.Branch)
	}

	a.addLog("🛡️ 护盘完成 %s ↔ %s [%s] (耗时 %.1fs): %s", incoming.DisplayName, selfName, final.Status, float64(final.DurationMs)/1000, final.Summary)

	// Send cross-peer conflict via THIS developer's own personal lark-cli (so 杨建's conflict speaks as 杨建的飞书 CLI,
	// 常钢's speaks as 常钢的飞书 CLI, never hijacking the Hub host's personal CLI).
	if hasText || hasSem {
		a.mu.Lock()
		fcfg := a.cfg.Feishu
		pairKey := final.RepoID + "|" + strings.ToLower(final.SourceName) + "|" + strings.ToLower(final.TargetName)
		canSendPersonal := fcfg.Enabled && fcfg.NotifyConflicts && fcfg.UseLarkCLI && notify.HasLarkCLI() &&
			time.Since(a.conflictSentAt[pairKey]) >= 30*time.Minute
		if canSendPersonal {
			a.conflictSentAt[pairKey] = time.Now()
		}
		a.mu.Unlock()
		if canSendPersonal {
			if fc := notify.NewFeishuClient(fcfg); fc != nil {
				if _, err := fc.SendConflictCard(ctx, final, ""); err == nil {
					final.FeishuNotified = true
				}
			}
		}
	}

	_ = a.postJSON(ctx, a.hubURL()+"/api/v1/conflicts", final)

	if hasText || hasSem {
		a.notifyUI(&protocol.Notification{
			ID:        newID("notif"),
			Level:     "error",
			Title:     fmt.Sprintf("⚠️ 冲突预警: %s ↔ %s", incoming.DisplayName, selfName),
			Subtitle:  fmt.Sprintf("%s (%s vs %s)", localState.RepoName, incoming.Branch, localState.Branch),
			Body:      final.Summary,
			CreatedAt: time.Now().UTC(),
		})
	}
}

func (a *Agent) runOfflineFallbackCheck(ctx context.Context, localState *gitops.RepoState, selfSnap, offlineSnap protocol.ChangeSnapshot) {
	start := time.Now()
	textConflicts, _ := gitops.CheckTextConflicts(ctx, localState.RepoPath, localState, offlineSnap)

	status := protocol.ConflictClean
	summary := fmt.Sprintf("离线兜底预检：与 %s 上次快照 (%s) 无文本冲突", offlineSnap.DisplayName, offlineSnap.Branch)
	if len(textConflicts) > 0 {
		status = protocol.ConflictText
		summary = fmt.Sprintf("离线兜底预检：与 %s 上次快照存在 %d 处文本冲突（%s）", offlineSnap.DisplayName, len(textConflicts), textConflicts[0].File)
	}

	rep := protocol.ConflictReport{
		ReportID:         newID("conf"),
		SourcePeerID:     selfSnap.PeerID,
		SourceName:       selfSnap.DisplayName,
		SourceBranch:     selfSnap.Branch,
		SourceSnapshotID: selfSnap.SnapshotID,
		TargetPeerID:     offlineSnap.PeerID,
		TargetName:       offlineSnap.DisplayName,
		TargetBranch:     offlineSnap.Branch,
		CheckerPeerID:    selfSnap.PeerID,
		OfflineFallback:  true,
		RepoID:           selfSnap.RepoID,
		RepoName:         selfSnap.RepoName,
		Status:           status,
		Stage:            "离线兜底完成",
		Summary:          summary,
		TextConflicts:    textConflicts,
		DurationMs:       time.Since(start).Milliseconds(),
		CreatedAt:        time.Now().UTC(),
	}
	_ = a.postJSON(ctx, a.hubURL()+"/api/v1/conflicts", rep)
}

func (a *Agent) watchLoop(ctx context.Context) {
	a.mu.RLock()
	interval := time.Duration(a.cfg.PollIntervalSec) * time.Second
	a.mu.RUnlock()
	if interval < 2*time.Second {
		interval = 2 * time.Second
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.sendHeartbeat(ctx)
			a.mu.RLock()
			paused := a.cfg.Paused
			globalWIP := a.cfg.EnableWIPWatch
			repos := append([]config.RepoConfig(nil), a.cfg.Repos...)
			a.mu.RUnlock()
			if !paused {
				for _, r := range repos {
					if !r.IsEnabled() {
						continue
					}
					wipOn := globalWIP
					if r.EnableWIPWatch != nil {
						wipOn = *r.EnableWIPWatch
					}
					if wipOn {
						a.ScanAndPublishRepo(ctx, r, false)
					}
				}
			}
		}
	}
}

// DiscoverAndConnectHub probes the LAN for an active MeshBot Hub and switches to it if found.
func (a *Agent) DiscoverAndConnectHub(ctx context.Context) (*discovery.Announcement, error) {
	ann, err := discovery.Discover(ctx, 2*time.Second)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	a.cfg.HubURL = strings.TrimRight(ann.HubURL, "/")
	a.state.HubURL = a.cfg.HubURL
	cfgCopy := *a.cfg
	cfgPath := a.cfgPath
	a.mu.Unlock()
	if cfgPath != "" {
		_ = config.Save(cfgPath, &cfgCopy)
	}
	a.addLog("📡 已自动发现并切换内网 Hub: %s (%s)", ann.HubURL, ann.HubName)
	a.notifyUI(nil)
	return ann, nil
}

func (a *Agent) sseLoop(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		err := a.connectSSE(ctx)
		if err != nil && ctx.Err() == nil {
			a.mu.Lock()
			wasConnected := a.state.Connected
			a.state.Connected = false
			embedHub := a.cfg.EmbedHub
			a.mu.Unlock()
			if wasConnected {
				a.addLog("与内网 Hub 断开连接，正在重试并探测局域网 Hub...")
			}
			a.notifyUI(nil)
			// Auto-discover LAN Hub when not running embedded Hub locally
			if !embedHub {
				if ann, derr := a.DiscoverAndConnectHub(ctx); derr == nil && ann != nil {
					continue
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
	}
}

func (a *Agent) connectSSE(ctx context.Context) error {
	a.mu.RLock()
	hubURL := strings.TrimRight(a.cfg.HubURL, "/")
	peerID := a.cfg.PeerID
	a.mu.RUnlock()

	endpoint := fmt.Sprintf("%s/api/v1/events?peer_id=%s", hubURL, url.QueryEscape(peerID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("sse status %d", resp.StatusCode)
	}

	go a.sendHeartbeat(ctx)

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		raw := strings.TrimPrefix(line, "data: ")
		var env struct {
			Type    protocol.HubEventType `json:"type"`
			Payload json.RawMessage       `json:"payload"`
		}
		if err := json.Unmarshal([]byte(raw), &env); err != nil {
			continue
		}
		a.handleHubEvent(ctx, env.Type, env.Payload)
	}
	return scanner.Err()
}

func (a *Agent) handleHubEvent(ctx context.Context, evtType protocol.HubEventType, payload json.RawMessage) {
	switch evtType {
	case protocol.EventStateSync:
		var st protocol.HubState
		if err := json.Unmarshal(payload, &st); err != nil {
			return
		}
		a.mu.Lock()
		st.HubURL = a.cfg.HubURL
		st.Connected = true
		a.state = st
		a.mu.Unlock()
		a.applyTeamSettings(st.TeamSettings)
		a.notifyUI(nil)

	case protocol.EventTeamSettings:
		var ts protocol.TeamSettings
		if err := json.Unmarshal(payload, &ts); err != nil {
			return
		}
		a.mu.Lock()
		cp := ts
		a.state.TeamSettings = &cp
		a.mu.Unlock()
		a.applyTeamSettings(&ts)
		a.notifyUI(nil)

	case protocol.EventThreadMessage:
		var tm protocol.ThreadMessage
		if err := json.Unmarshal(payload, &tm); err != nil {
			return
		}
		a.handleThreadMessage(ctx, tm, false)

	case protocol.EventPeerUpdate:
		var peers []protocol.PeerInfo
		if err := json.Unmarshal(payload, &peers); err != nil {
			return
		}
		a.mu.Lock()
		a.state.Connected = true
		a.state.Peers = peers
		a.state.UpdatedAt = time.Now().UTC()
		a.mu.Unlock()
		a.notifyUI(nil)

	case protocol.EventSnapshotBroadcast:
		var snap protocol.ChangeSnapshot
		if err := json.Unmarshal(payload, &snap); err != nil {
			return
		}
		go a.handleIncomingSnapshot(ctx, snap)

	case protocol.EventRecheckRequest:
		a.mu.RLock()
		enabledCount := 0
		for _, r := range a.cfg.Repos {
			if r.IsEnabled() {
				enabledCount++
			}
		}
		a.mu.RUnlock()
		a.addLog("🔄 收到 Hub/飞书触发的全员重新检测指令，正在重新扫描本地项目...")
		body := fmt.Sprintf("正在重新扫描 %d 个监听项目并对比队友改动...", enabledCount)
		if enabledCount == 0 {
			body = "当前尚未添加监听项目，请点击顶部状态栏「📁 监听项目」添加 Git 项目"
		}
		a.notifyUI(&protocol.Notification{
			ID:        newID("notif"),
			Level:     "info",
			Title:     "🔄 收到飞书全员重检指令",
			Subtitle:  "MeshBot",
			Body:      body,
			CreatedAt: time.Now().UTC(),
		})
		go a.TriggerAllReviews(ctx)

	case protocol.EventReviewReport:
		var rep protocol.ReviewReport
		if err := json.Unmarshal(payload, &rep); err != nil {
			return
		}
		a.mu.Lock()
		selfID := a.cfg.PeerID
		upsertReview(&a.state.Reviews, rep)
		a.state.UpdatedAt = time.Now().UTC()
		a.mu.Unlock()
		if rep.PeerID != selfID {
			if rep.Status == protocol.ReviewRunning {
				a.addLog("🤖 队友 %s 的 Bot 开始自检 %s @ %s (%s)", rep.DisplayName, rep.RepoName, rep.Branch, rep.Provider)
			} else {
				a.addLog("🤖 队友 %s 自检完成 [%s] %s @ %s: %s", rep.DisplayName, rep.Status, rep.RepoName, rep.Branch, rep.Summary)
			}
		}
		if rep.Status != protocol.ReviewRunning {
			go a.saveHistory()
		}
		a.notifyUI(nil)

	case protocol.EventConflictReport:
		var rep protocol.ConflictReport
		if err := json.Unmarshal(payload, &rep); err != nil {
			return
		}
		a.mu.Lock()
		selfID := a.cfg.PeerID
		upsertConflict(&a.state.Conflicts, rep)
		a.state.UpdatedAt = time.Now().UTC()
		a.mu.Unlock()
		if rep.CheckerPeerID != selfID {
			if rep.Status == protocol.ConflictRunning {
				a.addLog("🛡️ 队友 %s 的 Bot 正在对比 %s 的改动 (%s)", rep.TargetName, rep.SourceName, rep.RepoName)
			} else {
				a.addLog("🛡️ 队友 %s 护盘完成 [%s] %s ↔ %s: %s", rep.TargetName, rep.Status, rep.SourceName, rep.TargetName, rep.Summary)
			}
		}
		if rep.Status != protocol.ConflictRunning {
			go a.saveHistory()
		}

		var notif *protocol.Notification
		if rep.SourcePeerID == selfID && rep.CheckerPeerID != selfID &&
			(rep.Status == protocol.ConflictText || rep.Status == protocol.ConflictSemantic || rep.Status == protocol.ConflictBoth) {
			notif = &protocol.Notification{
				ID:        newID("notif"),
				Level:     "error",
				Title:     fmt.Sprintf("⚠️ %s 的 Bot 报告冲突", rep.TargetName),
				Subtitle:  fmt.Sprintf("%s (%s ↔ %s)", rep.RepoName, rep.SourceBranch, rep.TargetBranch),
				Body:      rep.Summary,
				CreatedAt: time.Now().UTC(),
			}
		}
		a.notifyUI(notif)
	}
}

func (a *Agent) refreshRepoIndex(ctx context.Context) {
	a.mu.Lock()
	repos := append([]config.RepoConfig(nil), a.cfg.Repos...)
	a.repoIDToPath = make(map[string]string)
	a.mu.Unlock()

	for _, r := range repos {
		if !r.IsEnabled() {
			continue
		}
		if st, err := gitops.InspectRepo(ctx, r.Path, r.RepoID, r.Name); err == nil {
			a.mu.Lock()
			repoID := st.RepoID
			if r.RepoID != "" {
				repoID = r.RepoID
			}
			a.repoIDToPath[repoID] = st.RepoPath
			// Seed initial fingerprint on startup so pre-existing dirty WIP does not fire a phantom review right after launch.
			if a.lastFP[st.RepoPath] == "" {
				a.lastFP[st.RepoPath] = st.Fingerprint
			}
			a.mu.Unlock()
		}
	}
}

func (a *Agent) sendHeartbeat(ctx context.Context) {
	a.mu.RLock()
	cfg := *a.cfg
	prov := a.runner.ResolvedProvider()
	a.mu.RUnlock()

	hostname, _ := os.Hostname()
	summaries := make([]protocol.RepoSummary, 0, len(cfg.Repos))
	for _, r := range cfg.Repos {
		if !r.IsEnabled() {
			continue
		}
		st, err := gitops.InspectRepo(ctx, r.Path, r.RepoID, r.Name)
		if err != nil {
			continue
		}
		a.mu.Lock()
		a.repoIDToPath[st.RepoID] = st.RepoPath
		a.mu.Unlock()
		summaries = append(summaries, protocol.RepoSummary{
			RepoID:        st.RepoID,
			RepoName:      st.RepoName,
			Branch:        st.Branch,
			HeadCommit:    st.HeadCommit,
			BaseCommit:    st.BaseCommit,
			IsDirty:       st.IsDirty,
			ChangedFiles:  st.ChangedFiles,
			RecentCommits: st.RecentCommits,
			UpdatedAt:     time.Now().UTC(),
		})
	}

	info := protocol.PeerInfo{
		PeerID:      cfg.PeerID,
		DisplayName: cfg.DisplayName,
		Hostname:    hostname,
		AIProvider:  prov,
		Online:      true,
		LastSeen:    time.Now().UTC(),
		Repos:       summaries,
	}
	_ = a.postJSON(ctx, a.hubURL()+"/api/v1/peers/heartbeat", info)
}

func (a *Agent) publishSnapshot(ctx context.Context, snap protocol.ChangeSnapshot) (*protocol.PublishSnapshotResponse, error) {
	body, err := json.Marshal(snap)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.hubURL()+"/api/v1/snapshots", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("hub snapshots status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out protocol.PublishSnapshotResponse
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return &out, nil
}

func (a *Agent) postJSON(ctx context.Context, endpoint string, v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

func (a *Agent) hubURL() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return strings.TrimRight(a.cfg.HubURL, "/")
}

func (a *Agent) startLocalAPI(addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/state", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(a.State())
	})
	mux.HandleFunc("/api/v1/inbox", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		repoPath := strings.TrimSpace(q.Get("repo"))
		branch := strings.TrimSpace(q.Get("branch"))
		issueKey := strings.ToUpper(strings.TrimSpace(q.Get("issue")))
		sessionID := strings.TrimSpace(q.Get("session"))
		markRead := q.Get("mark_read") == "1" || strings.EqualFold(q.Get("mark_read"), "true")

		out := a.ConsumeInbox(repoPath, branch, issueKey, sessionID, markRead)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("/api/v1/trigger/commit", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			RepoPath     string `json:"repo_path"`
			AgentSession string `json:"agent_session"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		a.mu.Lock()
		repos := append([]config.RepoConfig(nil), a.cfg.Repos...)
		if strings.TrimSpace(req.AgentSession) != "" {
			for _, rc := range repos {
				if req.RepoPath == "" || rc.Path == req.RepoPath {
					a.repoSessions[rc.Path] = strings.TrimSpace(req.AgentSession)
				}
			}
		}
		a.mu.Unlock()
		triggered := 0
		for _, rc := range repos {
			if !rc.IsEnabled() {
				continue
			}
			if req.RepoPath == "" || rc.Path == req.RepoPath {
				go a.ScanAndPublishRepo(context.Background(), rc, true)
				triggered++
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "async": true, "triggered": triggered})
	})
	mux.HandleFunc("/api/v1/trigger/autofix", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ReportID string `json:"report_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if err := a.TriggerAutoFix(context.Background(), req.ReportID); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "async": true, "report_id": req.ReportID})
	})
	mux.HandleFunc("/api/v1/conflicts/resolve", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ReportID string `json:"report_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		a.mu.RLock()
		eh := a.embeddedHub
		selfName := a.cfg.DisplayName
		a.mu.RUnlock()
		if eh != nil && req.ReportID != "" {
			eh.ResolveConflict(req.ReportID, selfName)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})
	mux.HandleFunc("/api/v1/trigger/check-all", func(w http.ResponseWriter, r *http.Request) {
		go a.TriggerAllReviews(context.Background())
		_ = a.TriggerCheckAll(context.Background())
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})
	mux.HandleFunc("/api/v1/issues/create", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			RepoPath    string `json:"repo_path"`
			Subject     string `json:"subject"`
			Description string `json:"description"`
			SyncFeishu  *bool  `json:"sync_feishu"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		syncFeishu := true
		if req.SyncFeishu != nil {
			syncFeishu = *req.SyncFeishu
		}
		item, err := a.CreateBotIssue(r.Context(), req.RepoPath, req.Subject, req.Description, syncFeishu)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":            true,
			"workitem_id":   item.ID,
			"serial_number": item.SerialNumber,
			"subject":       item.Subject,
			"status":        item.Status.DisplayName,
			"web_url":       item.WebURL,
		})
	})
	mux.HandleFunc("/api/v1/issues/stage", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			RepoPath   string `json:"repo_path"`
			WorkitemID string `json:"workitem_id"`
			Stage      string `json:"stage"`
			Summary    string `json:"summary"`
			SyncFeishu *bool  `json:"sync_feishu"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		syncFeishu := true
		if req.SyncFeishu != nil {
			syncFeishu = *req.SyncFeishu
		}
		res, err := a.UpdateIssueStage(r.Context(), req.RepoPath, req.WorkitemID, req.Stage, req.Summary, syncFeishu)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(res)
	})
	mux.HandleFunc("/api/v1/issues/unlink", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Target string `json:"target"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if err := a.UnlinkIssueFromRepo(req.Target); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})
	mux.HandleFunc("/api/v1/mr/create", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			RepoPath     string `json:"repo_path"`
			TargetBranch string `json:"target_branch"`
			Title        string `json:"title"`
			Description  string `json:"description"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		cr, err := a.CreateYunxiaoMR(r.Context(), req.RepoPath, req.TargetBranch, req.Title, req.Description)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":            true,
			"local_id":      cr.LocalID,
			"title":         cr.Title,
			"source_branch": cr.SourceBranch,
			"target_branch": cr.TargetBranch,
			"web_url":       cr.WebURL,
			"paused":        true,
			"message":       "已创建云效 MR（PR）到开发分支，流程在此暂停，等待人工审核合并。",
		})
	})

	a.mu.Lock()
	a.localServer = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	a.mu.Unlock()
	go func() {
		_ = a.localServer.Serve(ln)
	}()
	return nil
}

func upsertReview(list *[]protocol.ReviewReport, rep protocol.ReviewReport) {
	for i := range *list {
		if (*list)[i].ReportID == rep.ReportID {
			(*list)[i] = rep
			return
		}
	}
	*list = append([]protocol.ReviewReport{rep}, *list...)
	if len(*list) > 50 {
		*list = (*list)[:50]
	}
}

func upsertConflict(list *[]protocol.ConflictReport, rep protocol.ConflictReport) {
	for i := range *list {
		if (*list)[i].ReportID == rep.ReportID {
			(*list)[i] = rep
			return
		}
	}
	*list = append([]protocol.ConflictReport{rep}, *list...)
	if len(*list) > 50 {
		*list = (*list)[:50]
	}
}

func isIgnoredBranch(branch string, prefixes []string) bool {
	for _, p := range prefixes {
		p = strings.TrimSpace(p)
		if p != "" && strings.HasPrefix(branch, p) {
			return true
		}
	}
	return false
}

func allFilesIgnored(files, globs []string) bool {
	if len(globs) == 0 {
		return false
	}
	for _, f := range files {
		base := filepath.Base(f)
		matched := false
		for _, g := range globs {
			if ok, _ := filepath.Match(g, base); ok {
				matched = true
				break
			}
			if ok, _ := filepath.Match(g, f); ok {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func nonEmpty(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return v
}

func appendLiveLine(lines []string, line string, maxLines int) []string {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "hook: PreToolUse") || strings.HasPrefix(trimmed, "hook: PostToolUse") {
		return lines
	}
	r := []rune(trimmed)
	if len(r) > 120 {
		trimmed = string(r[:120]) + "…"
	}
	lines = append(lines, trimmed)
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return lines
}

func newID(prefix string) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return prefix + "-" + hex.EncodeToString(b)
}

var agentIssueKeyRe = regexp.MustCompile(`\b([A-Z]{2,10}-\d+)\b`)

// larkCLIListenerLoop runs the developer's own personal `lark-cli event consume im.message.receive_v1`
// in the background so each developer listens to their project's bound Feishu group using their own CLI
// without needing a shared Enterprise App Bot.
func (a *Agent) larkCLIListenerLoop(ctx context.Context) {
	backoff := 3 * time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		allowedChats := func() map[string]bool {
			a.mu.RLock()
			defer a.mu.RUnlock()
			out := make(map[string]bool)
			if cid := strings.TrimSpace(a.cfg.Feishu.ChatIDForStage(a.cfg.Yunxiao.StageFilter)); cid != "" {
				out[cid] = true
			}
			for _, cid := range a.cfg.Feishu.StageChatMap {
				if cid = strings.TrimSpace(cid); cid != "" {
					out[cid] = true
				}
			}
			if cid := strings.TrimSpace(a.cfg.Feishu.ChatID); cid != "" {
				out[cid] = true
			}
			return out
		}

		a.mu.Lock()
		a.larkCLIListening = true
		a.mu.Unlock()
		a.notifyUI(nil)

		err := notify.StartLarkCLIListener(
			ctx,
			allowedChats,
			func(tm protocol.ThreadMessage) {
				a.handleThreadMessage(ctx, tm, true)
			},
			func(msg string) {
				a.addLog("%s", msg)
			},
		)

		a.mu.Lock()
		a.larkCLIListening = false
		a.mu.Unlock()
		a.notifyUI(nil)

		if ctx.Err() != nil {
			return
		}
		if err != nil {
			a.addLog("⚠️ 个人 lark-cli 飞书监听退出 (%v)，%ds 后重试", err, int(backoff.Seconds()))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 60*time.Second {
			backoff *= 2
		}
	}
}

// handleThreadMessage processes an incoming Feishu group message from either the personal lark-cli
// event stream or Hub SSE, links it to its Yunxiao task, alerts when @mentioned, and optionally
// auto-triggers the bound coding Agent to inspect & fix the reported issue.
func (a *Agent) handleThreadMessage(ctx context.Context, tm protocol.ThreadMessage, fromLocalLarkCLI bool) {
	a.mu.Lock()
	// Deduplicate by MessageID
	if tm.MessageID != "" {
		for _, prev := range a.state.ThreadMessages {
			if prev.MessageID == tm.MessageID {
				a.mu.Unlock()
				return
			}
		}
	}
	// Resolve IssueKey via TeamSettings.IssueThreads, existing thread messages, or regex
	if tm.IssueKey == "" && tm.RootID != "" && a.state.TeamSettings != nil {
		for ik, rid := range a.state.TeamSettings.IssueThreads {
			if rid == tm.RootID {
				tm.IssueKey = ik
				break
			}
		}
	}
	if tm.IssueKey == "" && (tm.RootID != "" || tm.ParentID != "") {
		for _, prev := range a.state.ThreadMessages {
			if prev.IssueKey == "" {
				continue
			}
			if (tm.RootID != "" && (prev.MessageID == tm.RootID || prev.RootID == tm.RootID)) ||
				(tm.ParentID != "" && prev.MessageID == tm.ParentID) {
				tm.IssueKey = prev.IssueKey
				break
			}
		}
	}
	if tm.IssueKey == "" {
		if m := agentIssueKeyRe.FindStringSubmatch(strings.ToUpper(tm.Text)); len(m) == 2 {
			tm.IssueKey = m[1]
		}
	}
	if tm.CreatedAt.IsZero() {
		tm.CreatedAt = time.Now().UTC()
	}

	a.state.ThreadMessages = append([]protocol.ThreadMessage{tm}, a.state.ThreadMessages...)
	if len(a.state.ThreadMessages) > 200 {
		a.state.ThreadMessages = a.state.ThreadMessages[:200]
	}
	selfDisplay := strings.ToLower(strings.TrimSpace(a.cfg.DisplayName))
	autoFixOnMention := a.cfg.Feishu.AutoFixOnMention
	a.mu.Unlock()

	// Forward locally captured lark-cli messages to the Hub so teammates stay in sync without a shared Bot
	if fromLocalLarkCLI {
		go func(m protocol.ThreadMessage) {
			_ = a.postJSON(context.Background(), a.hubURL()+"/api/v1/threads", m)
		}(tm)
	}

	// Check if any @mention targets this user or their bot
	id := a.ResolveIdentity(ctx)
	mentionedMe := false
	mentionedBot := false
	for _, m := range tm.Mentions {
		ml := strings.ToLower(strings.TrimSpace(m))
		if ml == "" {
			continue
		}
		if (selfDisplay != "" && (strings.Contains(ml, selfDisplay) || strings.Contains(selfDisplay, ml))) ||
			(id.YunxiaoName != "" && (strings.Contains(m, id.YunxiaoName) || strings.Contains(id.YunxiaoName, m))) ||
			(id.GitName != "" && (strings.Contains(ml, strings.ToLower(id.GitName)) || strings.Contains(strings.ToLower(id.GitName), ml))) {
			mentionedMe = true
		}
		if strings.Contains(m, "露娜") || strings.Contains(ml, "meshbot") || strings.Contains(ml, "bot") || strings.Contains(ml, "luna") || strings.Contains(ml, "飞书 cli") || strings.Contains(ml, "lark") {
			mentionedBot = true
		}
	}
	// Personal lark-cli bots only receive group messages when @mentioned (or subscribed to all group msgs),
	// so any @mention in a personal lark-cli event is worth highlighting.
	if fromLocalLarkCLI && len(tm.Mentions) > 0 && !mentionedMe && !mentionedBot {
		mentionedBot = true
	}

	tag := tm.IssueKey
	if tag == "" {
		tag = "飞书群"
	}
	sender := tm.SenderName
	if sender == "" {
		sender = "同事"
	}
	a.addLog("💬 [%s] %s: %s", tag, sender, tm.Text)

	// Ignore MeshBot's own status cards, conflict alerts, and ack replies to prevent self-triggering loops,
	// while still alerting on teammate personal CLI bots (e.g. 杨建的飞书 CLI / 常钢的飞书 CLI).
	isSelfBotCard := strings.TrimSpace(tm.SenderName) == "飞书 CLI" ||
		strings.Contains(tm.SenderName, "露娜") ||
		strings.Contains(tm.Text, "<card title=\"📡 MeshBot") ||
		strings.Contains(tm.Text, "MeshBot 内网协同状态") ||
		strings.Contains(tm.Text, "跨人代码冲突：") ||
		strings.Contains(tm.Text, "接口/口径需拍板：") ||
		strings.HasPrefix(strings.TrimSpace(tm.Text), "✅ 已收到（")

	// Ignore CC-only FYI messages (e.g. "抄送：@阿卜杜瓦吉普..." where the user is only listed in the CC footer
	// and not directly addressed in the main body) so other vertical lines' review reports don't cause false alerts.
	ccOnly := isCCOnlyMention(tm.Text, selfDisplay, id.YunxiaoName, id.GitName)

	var notif *protocol.Notification
	if (mentionedMe || mentionedBot) && !isSelfBotCard && !ccOnly && time.Since(tm.CreatedAt) < 3*time.Minute {
		title := fmt.Sprintf("💬 飞书群 @你 [%s]", tag)
		if !mentionedMe && mentionedBot {
			title = fmt.Sprintf("🤖 飞书群 @机器人 [%s]", tag)
		}
		notif = &protocol.Notification{
			ID:        newID("notif"),
			Level:     "warning",
			Title:     title,
			Subtitle:  fmt.Sprintf("%s 发来新反馈（可在看板一键发给 Agent 或自动修复）", sender),
			Body:      tm.Text,
			CreatedAt: time.Now().UTC(),
		}
	}
	a.notifyUI(notif)

	// Optional auto-trigger: when enabled, automatically dispatch the bound coding Agent to inspect & fix
	if autoFixOnMention && (mentionedMe || mentionedBot) && !isSelfBotCard && !ccOnly && time.Since(tm.CreatedAt) < 3*time.Minute {
		coolKey := tm.IssueKey
		if coolKey == "" {
			coolKey = tm.RootID
		}
		if coolKey == "" {
			coolKey = "global"
		}
		a.mu.Lock()
		lastAt := a.mentionFixAt[coolKey]
		shouldTrigger := time.Since(lastAt) >= 60*time.Second
		if shouldTrigger {
			a.mentionFixAt[coolKey] = time.Now()
		}
		feishuCfg := a.cfg.Feishu
		a.mu.Unlock()
		if shouldTrigger {
			go func() {
				// Reply a quick ack in the Feishu thread when explicitly @mentioned so the user sees immediate feedback
				replyTarget := tm.RootID
				if replyTarget == "" {
					replyTarget = tm.MessageID
				}
				if replyTarget != "" && feishuCfg.Enabled {
					if fc := notify.NewFeishuClient(feishuCfg); fc != nil {
						ack := fmt.Sprintf("✅ 已收到（%s），已同步到看板并启动 Agent 自动排查修复，可在 MeshBot 状态栏「执行中」查看进度。", tag)
						_ = fc.ReplyInThread(context.Background(), replyTarget, ack)
					}
				}
				if err := a.TriggerFeishuAutoFix(ctx, tm.IssueKey, "", ""); err != nil {
					a.addLog("⚠️ 飞书 @反馈自动修复启动失败: %v", err)
				}
			}()
		}
	}
}

// BuildFeishuAgentPrompt composes a complete, ready-to-paste prompt combining the Yunxiao task info
// and the full chronological Feishu thread context so a coding Agent can inspect and fix immediately.
func (a *Agent) BuildFeishuAgentPrompt(issueKey, issueTitle, branch string, msgs []protocol.ThreadMessage) string {
	var b strings.Builder
	b.WriteString("【飞书研发群最新反馈 / 协同上下文】\n")
	if issueKey != "" {
		b.WriteString("关联工单: " + issueKey)
		if issueTitle != "" {
			b.WriteString(" · " + issueTitle)
		}
		b.WriteString("\n")
	}
	if branch != "" {
		b.WriteString("当前分支: " + branch + "\n")
	}
	b.WriteString("\n群聊完整上下文（按时间顺序）：\n")

	ordered := append([]protocol.ThreadMessage(nil), msgs...)
	sort.Slice(ordered, func(i, j int) bool {
		return ordered[i].CreatedAt.Before(ordered[j].CreatedAt)
	})
	if len(ordered) > 12 {
		ordered = ordered[len(ordered)-12:]
	}
	for _, m := range ordered {
		sender := m.SenderName
		if sender == "" {
			sender = m.SenderID
		}
		if sender == "" {
			sender = "群成员"
		}
		b.WriteString(fmt.Sprintf("- [%s] %s: %s\n", m.CreatedAt.Local().Format("15:04"), sender, m.Text))
	}
	b.WriteString("\n请根据上述飞书群里同事反馈的问题或拍板口径：\n")
	b.WriteString("1. 先核对当前任务代码逻辑，定位具体原因；\n")
	b.WriteString("2. 按群里对齐的口径原地修复并跑通相关单测；\n")
	b.WriteString("3. 修改完成后按 MeshBot 规范调用 `mesh_review_local(wait=true)` 复审。\n")
	return b.String()
}

// TriggerFeishuAutoFix dispatches the local coding Agent (preferring the task's bound agent_session)
// to inspect and fix code based on the latest Feishu group feedback for issueKey.
func (a *Agent) TriggerFeishuAutoFix(ctx context.Context, issueKey, repoPath, customPrompt string) error {
	a.mu.RLock()
	// Locate local repo path
	localPath := strings.TrimSpace(repoPath)
	var repoName, repoID, branch string
	for _, r := range a.cfg.Repos {
		if !r.IsEnabled() {
			continue
		}
		if localPath != "" && r.Path == localPath {
			repoName = r.Name
			repoID = r.RepoID
			break
		}
		if issueKey != "" && strings.EqualFold(r.LinkedIssueKey, issueKey) {
			localPath = r.Path
			repoName = r.Name
			repoID = r.RepoID
			break
		}
	}
	if localPath == "" {
		for _, r := range a.cfg.Repos {
			if r.IsEnabled() {
				localPath = r.Path
				repoName = r.Name
				repoID = r.RepoID
				if issueKey == "" && r.LinkedIssueKey != "" {
					issueKey = strings.ToUpper(strings.TrimSpace(r.LinkedIssueKey))
				}
				break
			}
		}
	} else if issueKey == "" {
		for _, r := range a.cfg.Repos {
			if r.Path == localPath && r.LinkedIssueKey != "" {
				issueKey = strings.ToUpper(strings.TrimSpace(r.LinkedIssueKey))
				break
			}
		}
	}
	agentSession := a.repoSessions[localPath]
	var matchedMsgs []protocol.ThreadMessage
	for _, tm := range a.state.ThreadMessages {
		if issueKey == "" || strings.EqualFold(tm.IssueKey, issueKey) {
			matchedMsgs = append(matchedMsgs, tm)
		}
	}
	selfID := a.cfg.PeerID
	selfName := a.cfg.DisplayName
	a.mu.RUnlock()

	if localPath == "" {
		return fmt.Errorf("未找到已启用的本地监听仓库")
	}
	if st, err := gitops.InspectRepo(ctx, localPath, repoID, repoName); err == nil {
		branch = st.Branch
	}

	prompt := strings.TrimSpace(customPrompt)
	if prompt == "" {
		prompt = a.BuildFeishuAgentPrompt(issueKey, "", branch, matchedMsgs)
	}
	summary := "响应飞书群 @反馈自动排查与修复"
	if issueKey != "" {
		summary = fmt.Sprintf("[%s] 响应飞书群 @反馈自动排查与修复", issueKey)
	}
	var linked *protocol.LinkedIssue
	if issueKey != "" {
		linked = &protocol.LinkedIssue{SerialNumber: issueKey}
	}
	synth := protocol.ReviewReport{
		ReportID:     newID("feishu-fix"),
		PeerID:       selfID,
		DisplayName:  selfName,
		RepoID:       repoID,
		RepoName:     repoName,
		Branch:       branch,
		LinkedIssue:  linked,
		AgentSession: agentSession,
		Status:       protocol.ReviewIssues,
		Summary:      summary,
		FixPrompt:    prompt,
		CreatedAt:    time.Now().UTC(),
	}
	a.addLog("⚡ 已根据飞书群反馈启动自动修复 [%s] (仓库=%s, 会话=%s)", issueKey, repoName, agentSession)
	go a.runAutoFixLoop(ctx, localPath, synth)
	return nil
}

// ConsumeInbox returns unread Feishu group messages relevant to a live coding Agent's working directory / branch / issue,
// ensuring multi-session isolation (an Agent in repo A never receives messages for repo B's issue).
func (a *Agent) ConsumeInbox(repoPath, branch, issueKey, sessionID string, markRead bool) map[string]any {
	id := a.ResolveIdentity(context.Background())
	a.mu.Lock()
	defer a.mu.Unlock()

	// Record live session -> repo binding so MeshBot knows which session owns this repo
	matchedRepo := false
	resolvedRepo := ""
	if repoPath != "" {
		cleanRepo := filepath.Clean(repoPath)
		for _, r := range a.cfg.Repos {
			if !r.IsEnabled() {
				continue
			}
			rc := filepath.Clean(r.Path)
			if cleanRepo == rc || strings.HasPrefix(cleanRepo, rc+string(filepath.Separator)) {
				matchedRepo = true
				resolvedRepo = rc
				if issueKey == "" && r.LinkedIssueKey != "" {
					issueKey = strings.ToUpper(strings.TrimSpace(r.LinkedIssueKey))
				}
				if sessionID != "" {
					a.repoSessions[rc] = sessionID
				}
				break
			}
		}
	}
	if issueKey == "" && branch != "" {
		if m := agentIssueKeyRe.FindStringSubmatch(strings.ToUpper(branch)); len(m) == 2 {
			issueKey = m[1]
		}
	}

	// If caller passed a repo path that isn't monitored by MeshBot and has no issueKey, stay silent (zero noise)
	if repoPath != "" && !matchedRepo && issueKey == "" {
		return map[string]any{"count": 0, "messages": []any{}}
	}

	consumerKey := sessionID
	if consumerKey == "" {
		consumerKey = issueKey
	}
	if consumerKey == "" {
		consumerKey = resolvedRepo
	}
	if consumerKey == "" {
		consumerKey = "default"
	}

	cutoff := time.Now().Add(-30 * time.Minute)
	selfDisplay := strings.ToLower(strings.TrimSpace(a.cfg.DisplayName))
	var unread []protocol.ThreadMessage
	for _, tm := range a.state.ThreadMessages {
		if tm.MessageID == "" || tm.CreatedAt.Before(cutoff) {
			continue
		}
		// Skip MeshBot's own status cards & CC-only FYI reports from other vertical lines
		if strings.TrimSpace(tm.SenderName) == "飞书 CLI" ||
			strings.Contains(tm.SenderName, "露娜") ||
			strings.Contains(tm.Text, "MeshBot 内网协同状态") ||
			strings.Contains(tm.Text, "跨人代码冲突：") ||
			strings.HasPrefix(strings.TrimSpace(tm.Text), "✅ 已收到（") ||
			isCCOnlyMention(tm.Text, selfDisplay, id.YunxiaoName, id.GitName) {
			continue
		}
		// Check if message directly @mentions this user or their personal CLI bot
		directlyMentionsMe := false
		for _, m := range tm.Mentions {
			ml := strings.ToLower(strings.TrimSpace(m))
			if ml == "" {
				continue
			}
			if (selfDisplay != "" && (strings.Contains(ml, selfDisplay) || strings.Contains(selfDisplay, ml))) ||
				(id.YunxiaoName != "" && (strings.Contains(m, id.YunxiaoName) || strings.Contains(id.YunxiaoName, m))) ||
				(id.GitName != "" && (strings.Contains(ml, strings.ToLower(id.GitName)) || strings.Contains(strings.ToLower(id.GitName), ml))) ||
				strings.Contains(ml, "飞书 cli") {
				directlyMentionsMe = true
				break
			}
		}
		// Match if EITHER linked to this issueKey OR directly @mentions me (even if sender omitted the UVUN-xxxx key)
		issueMatched := issueKey != "" && (strings.EqualFold(tm.IssueKey, issueKey) || strings.Contains(strings.ToUpper(tm.Text), issueKey))
		if !issueMatched && !directlyMentionsMe {
			continue
		}
		delivKey := consumerKey + "|" + tm.MessageID
		if a.deliveredInbox[delivKey] {
			continue
		}
		unread = append(unread, tm)
		if markRead {
			a.deliveredInbox[delivKey] = true
		}
	}

	// Return chronological order (oldest -> newest) for natural reading
	sort.Slice(unread, func(i, j int) bool {
		return unread[i].CreatedAt.Before(unread[j].CreatedAt)
	})
	msgs := make([]map[string]any, 0, len(unread))
	for _, m := range unread {
		sender := m.SenderName
		if sender == "" {
			sender = m.SenderID
		}
		msgs = append(msgs, map[string]any{
			"message_id": m.MessageID,
			"issue_key":  m.IssueKey,
			"sender":     sender,
			"mentions":   m.Mentions,
			"text":       m.Text,
			"created_at": m.CreatedAt.Local().Format("15:04:05"),
		})
	}
	if len(msgs) > 0 && markRead {
		sid := sessionID
		if len(sid) > 12 {
			sid = sid[:12]
		}
		if sid == "" {
			sid = "local"
		}
		go a.addLog("📥 已通过 Hook/MCP 注入 %d 条飞书反馈到活跃 Agent (%s)", len(msgs), sid)
	}
	return map[string]any{
		"count":     len(msgs),
		"issue_key": issueKey,
		"repo":      resolvedRepo,
		"messages":  msgs,
	}
}

// isCCOnlyMention returns true when a Feishu message has a "抄送" (CC) section and the user
// (or their bot) is ONLY mentioned inside that CC section rather than in the main body.
func isCCOnlyMention(text string, selfHints ...string) bool {
	idx := strings.Index(text, "抄送")
	if idx < 0 {
		return false
	}
	body := strings.ToLower(text[:idx])
	ccPart := strings.ToLower(text[idx:])
	// If the main body already explicitly mentions the user or their bot, it's NOT CC-only.
	checks := []string{"@飞书 cli", "飞书 cli"}
	for _, h := range selfHints {
		if hl := strings.ToLower(strings.TrimSpace(h)); hl != "" {
			checks = append(checks, hl)
		}
	}
	inBody := false
	inCC := false
	for _, k := range checks {
		if strings.Contains(body, k) {
			inBody = true
		}
		if strings.Contains(ccPart, k) {
			inCC = true
		}
	}
	return inCC && !inBody
}

// buildReviewTeamContext summarizes recent Feishu group decisions & Yunxiao issue notes for the given issueKey
// so MeshBot's stateless SelfReview does not repeatedly block on already-decided or handed-off items.
func (a *Agent) buildReviewTeamContext(issueKey string) string {
	a.mu.RLock()
	defer a.mu.RUnlock()

	var lines []string
	if issueKey != "" {
		if note := strings.TrimSpace(a.issueNotes[issueKey]); note != "" {
			lines = append(lines, fmt.Sprintf("- [工单最新进展 %s] %s", issueKey, note))
		}
	}
	collected := 0
	for _, tm := range a.state.ThreadMessages {
		if collected >= 6 {
			break
		}
		if strings.Contains(tm.Text, "MeshBot 内网协同状态") || strings.Contains(tm.Text, "跨人代码冲突：") || strings.HasPrefix(strings.TrimSpace(tm.Text), "✅ 已收到（") {
			continue
		}
		if issueKey != "" && !strings.EqualFold(tm.IssueKey, issueKey) && !strings.Contains(strings.ToUpper(tm.Text), strings.ToUpper(issueKey)) {
			continue
		}
		sender := tm.SenderName
		if sender == "" {
			sender = "群成员"
		}
		txt := strings.TrimSpace(strings.ReplaceAll(tm.Text, "\n", " "))
		r := []rune(txt)
		if len(r) > 260 {
			txt = string(r[:260]) + "…"
		}
		lines = append(lines, fmt.Sprintf("- [%s %s] %s", tm.CreatedAt.Local().Format("15:04"), sender, txt))
		collected++
	}
	return strings.Join(lines, "\n")
}
