package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"mesh-bot/internal/agent"
	"mesh-bot/internal/config"
	"mesh-bot/internal/discovery"
	"mesh-bot/internal/hub"
	"mesh-bot/internal/mcp"
	"mesh-bot/internal/notify"
	"mesh-bot/internal/protocol"
	"mesh-bot/internal/trayapp"
	"mesh-bot/internal/updater"
	"mesh-bot/internal/yunxiao"
)

func main() {
	if len(os.Args) < 2 {
		runApp(nil)
		return
	}

	sub := os.Args[1]
	args := os.Args[2:]
	switch sub {
	case "app":
		runApp(args)
	case "hub":
		runHub(args)
	case "daemon":
		runDaemon(args)
	case "init":
		runInit(args)
	case "import-koklam":
		runImportKoklam(args)
	case "test-feishu":
		runTestFeishu(args)
	case "trigger":
		runTrigger(args)
	case "status":
		runStatus(args)
	case "version":
		fmt.Println("MeshBot", updater.CurrentLabel())
	case "update":
		runUpdate()
	case "yunxiao":
		runYunxiao(args)
	case "mcp":
		runMCP(args)
	case "inbox":
		runInbox(args)
	case "discover":
		runDiscover()
	case "-h", "--help", "help":
		printUsage()
	default:
		// If flags were passed directly (e.g. mesh-bot --embed-hub), treat as `app`
		if strings.HasPrefix(sub, "-") {
			runApp(os.Args[1:])
			return
		}
		fmt.Fprintf(os.Stderr, "Unknown subcommand: %s\n\n", sub)
		printUsage()
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Print(`MeshBot — 内网多人实时协同评审与冲突检测 Bot（MyGo 状态栏版）

用法:
  mesh-bot [app] [flags]      启动 MyGo 顶部状态栏应用 + 本机 Bot Daemon（默认）
  mesh-bot hub [flags]        仅启动无界面内网 Hub 调度节点
  mesh-bot daemon [flags]     仅启动无界面本机 Bot Daemon（适合 SSH / 终端使用）
  mesh-bot init [flags]       初始化或更新配置文件并安装 Git post-commit Hook
  mesh-bot import-koklam      直接从 ~/.koklam-pr-bot/config.json 导入 AI 配置
  mesh-bot test-feishu        发送测试卡片验证飞书群 Webhook 连通性
  mesh-bot trigger [repo]     手动触发本机 Bot 自检与跨人冲突检测
  mesh-bot status             在终端查看在线队友、评审和冲突状态
  mesh-bot update             检查并拉取最新代码重新编译 MeshBot.app
  mesh-bot yunxiao repos      通过本机 aliyun CLI 列出云效代码库及本机克隆匹配
  mesh-bot yunxiao branches   查询指定云效仓库最新活跃分支与提交记录
  mesh-bot mcp                启动异步 stdio MCP Server（供 agy/claude/codex/opencode 接入）
  mesh-bot inbox              检查当前仓库/分支关联的飞书群未读反馈（供 Agent PostToolUse Hook 实时注入）
  mesh-bot discover           自动扫描局域网内正在运行的 MeshBot Hub
  mesh-bot version            显示当前版本与 Commit SHA

常用示例:
  1. 队长（同时启动内网 Hub + 状态栏 Bot）:
     mesh-bot app --name Alice --embed-hub --repo /path/to/repo

  2. 队友（直连内网 Hub，或通过 SSH 端口转发 ssh -L 19810:127.0.0.1:19810 alice@host）:
     mesh-bot app --name Bob --hub http://192.168.1.10:19810 --repo /path/to/repo
`)
}

func loadAndApplyFlags(fs *flag.FlagSet, args []string) (*config.Config, string, string) {
	cfgPath := fs.String("config", config.DefaultPath(), "配置文件路径")
	name := fs.String("name", "", "你的显示名称（如 Alice）")
	hubURL := fs.String("hub", "", "内网 Hub 地址（如 http://192.168.1.10:19810）")
	embedHub := fs.Bool("embed-hub", false, "同时在本机内嵌启动 Hub")
	hubListen := fs.String("hub-listen", "", "内嵌 Hub 监听地址（默认 :19810）")
	localAPI := fs.String("local-api", "", "本机控制 API 地址（默认 127.0.0.1:19820）")
	aiCLI := fs.String("ai", "", "本地 AI CLI（auto|codex|claude|agy|pi|opencode|gemini|mock|disabled）")
	model := fs.String("model", "", "可选模型覆盖（如 gpt-6.2-sol）")
	effort := fs.String("effort", "", "推理强度（low|medium|high）")
	feishuURL := fs.String("feishu-webhook", "", "飞书群自定义机器人 Webhook URL（仅推送多人冲突与需拍板事项）")
	feishuSecret := fs.String("feishu-secret", "", "可选：飞书群机器人签名校验 Secret")
	feishuAppID := fs.String("feishu-app-id", "", "飞书企业自建应用 App ID（支持卡片按钮回调与长连接）")
	feishuAppSecret := fs.String("feishu-app-secret", "", "飞书企业自建应用 App Secret")
	feishuChatID := fs.String("feishu-chat-id", "", "飞书目标群聊 Chat ID（oc_xxx）")
	repoPath := fs.String("repo", "", "添加要监听的本地 Git 仓库路径")
	_ = fs.Parse(args)

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatalf("加载配置失败: %v", err)
	}
	changed := false
	if *name != "" {
		cfg.DisplayName = *name
		changed = true
	}
	if *hubURL != "" {
		cfg.HubURL = strings.TrimRight(*hubURL, "/")
		changed = true
	}
	if *embedHub {
		cfg.EmbedHub = true
		changed = true
	}
	if *hubListen != "" {
		cfg.HubListenAddr = *hubListen
		changed = true
	}
	if *localAPI != "" {
		cfg.LocalAPIAddr = *localAPI
		changed = true
	}
	if *aiCLI != "" {
		cfg.AICLI = *aiCLI
		changed = true
	}
	if *model != "" {
		cfg.ReviewModel = *model
		changed = true
	}
	if *effort != "" {
		cfg.ReasoningEffort = *effort
		changed = true
	}
	if *feishuURL != "" {
		cfg.Feishu.WebhookURL = strings.TrimSpace(*feishuURL)
		cfg.Feishu.Enabled = true
		changed = true
	}
	if *feishuSecret != "" {
		cfg.Feishu.Secret = strings.TrimSpace(*feishuSecret)
		changed = true
	}
	if *feishuAppID != "" {
		cfg.Feishu.AppID = strings.TrimSpace(*feishuAppID)
		cfg.Feishu.Enabled = true
		changed = true
	}
	if *feishuAppSecret != "" {
		cfg.Feishu.AppSecret = strings.TrimSpace(*feishuAppSecret)
		cfg.Feishu.Enabled = true
		changed = true
	}
	if *feishuChatID != "" {
		cfg.Feishu.ChatID = strings.TrimSpace(*feishuChatID)
		changed = true
	}
	if changed {
		_ = config.Save(*cfgPath, cfg)
	}
	return cfg, *cfgPath, *repoPath
}

func runApp(args []string) {
	fs := flag.NewFlagSet("app", flag.ExitOnError)
	cfg, cfgPath, repoPath := loadAndApplyFlags(fs, args)

	if lockFile, ok := acquireSingleInstanceLock(filepath.Dir(cfgPath)); !ok {
		log.Print("MeshBot.app 已在运行中，跳过重复启动")
		return
	} else {
		defer lockFile.Close()
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ag := agent.New(cfg, cfgPath)
	if repoPath != "" {
		if _, err := ag.AddRepo(ctx, repoPath, true); err != nil {
			log.Printf("添加仓库 %s 失败: %v", repoPath, err)
		}
	}

	if err := trayapp.Run(ctx, ag); err != nil {
		log.Fatalf("MyGo 状态栏应用启动失败: %v", err)
	}
}

func runHub(args []string) {
	fs := flag.NewFlagSet("hub", flag.ExitOnError)
	listen := fs.String("listen", ":19810", "Hub 监听地址")
	feishuURL := fs.String("feishu-webhook", "", "飞书群自定义机器人 Webhook URL")
	feishuSecret := fs.String("feishu-secret", "", "可选：飞书群机器人签名校验 Secret")
	feishuAppID := fs.String("feishu-app-id", "", "飞书自建应用 App ID")
	feishuAppSecret := fs.String("feishu-app-secret", "", "飞书自建应用 App Secret")
	feishuChatID := fs.String("feishu-chat-id", "", "飞书目标群聊 Chat ID")
	_ = fs.Parse(args)

	h := hub.New()
	if strings.TrimSpace(*feishuURL) != "" || (strings.TrimSpace(*feishuAppID) != "" && strings.TrimSpace(*feishuAppSecret) != "") {
		h.SetFeishu(notify.NewFeishuClient(notify.FeishuConfig{
			Enabled:             true,
			AppID:               strings.TrimSpace(*feishuAppID),
			AppSecret:           strings.TrimSpace(*feishuAppSecret),
			ChatID:              strings.TrimSpace(*feishuChatID),
			WebhookURL:          strings.TrimSpace(*feishuURL),
			Secret:              strings.TrimSpace(*feishuSecret),
			NotifyConflicts:     true,
			NotifyNeedsDecision: true,
		}))
		log.Printf("已启用飞书群多人协调机器人通知")
	}
	bound, err := h.Start(*listen)
	if err != nil {
		log.Fatalf("Hub 启动失败: %v", err)
	}
	beaconCtx, beaconCancel := context.WithCancel(context.Background())
	defer beaconCancel()
	_ = discovery.StartBeacon(beaconCtx, *listen, "MeshBot-Hub")
	log.Printf("MeshBot Hub 已启动: http://%s", bound)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = h.Shutdown(ctx)
}

func runDaemon(args []string) {
	fs := flag.NewFlagSet("daemon", flag.ExitOnError)
	cfg, cfgPath, repoPath := loadAndApplyFlags(fs, args)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ag := agent.New(cfg, cfgPath)
	ag.SetUpdateHandler(func(st protocol.HubState, notif *protocol.Notification) {
		if notif != nil {
			log.Printf("[通知] %s | %s — %s", notif.Title, notif.Subtitle, notif.Body)
		}
	})

	if err := ag.Start(ctx); err != nil {
		log.Fatalf("Agent 启动失败: %v", err)
	}
	if repoPath != "" {
		if _, err := ag.AddRepo(ctx, repoPath, true); err != nil {
			log.Printf("添加仓库 %s 失败: %v", repoPath, err)
		}
	}
	log.Printf("MeshBot Daemon 运行中 (Peer=%s, Hub=%s, AI=%s)", cfg.DisplayName, cfg.HubURL, ag.ResolvedAIProvider())

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh
	ag.Stop()
}

func runInit(args []string) {
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	cfg, cfgPath, repoPath := loadAndApplyFlags(fs, args)
	ag := agent.New(cfg, cfgPath)
	if repoPath != "" {
		rc, err := ag.AddRepo(context.Background(), repoPath, true)
		if err != nil {
			log.Fatalf("添加仓库失败: %v", err)
		}
		fmt.Printf("已添加仓库 %s (repo_id=%s) 并安装 post-commit hook\n", rc.Path, rc.RepoID)
	}
	fmt.Printf("配置已保存到: %s\n", cfgPath)
}

func runImportKoklam(args []string) {
	fs := flag.NewFlagSet("import-koklam", flag.ExitOnError)
	cfgPath := fs.String("config", config.DefaultPath(), "配置文件路径")
	withRepos := fs.Bool("with-repos", false, "可选：同时导入 local_repo_map 中的本地仓库（默认 false，推荐按需单独添加项目）")
	_ = fs.Parse(args)

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatalf("加载配置失败: %v", err)
	}
	ag := agent.New(cfg, *cfgPath)
	res, err := ag.ImportFromKoklam(context.Background(), *withRepos)
	if err != nil {
		log.Fatalf("导入失败: %v", err)
	}
	fmt.Printf("已从 %s 导入：\n  AI CLI: %s\n  Model:  %s\n  Effort: %s\n  Bins:   %v\n  Repos:  %v\n配置已保存到: %s\n",
		res.SourcePath, res.AIProvider, res.ReviewModel, res.Effort, res.ImportedBins, res.ImportedRepos, *cfgPath)
}

func runTestFeishu(args []string) {
	fs := flag.NewFlagSet("test-feishu", flag.ExitOnError)
	cfgPath := fs.String("config", config.DefaultPath(), "配置文件路径")
	webhook := fs.String("feishu-webhook", "", "临时覆盖飞书 Webhook URL")
	secret := fs.String("feishu-secret", "", "临时覆盖飞书签名 Secret")
	_ = fs.Parse(args)

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatalf("加载配置失败: %v", err)
	}
	if *webhook != "" {
		cfg.Feishu.WebhookURL = strings.TrimSpace(*webhook)
		cfg.Feishu.Enabled = true
	}
	if *secret != "" {
		cfg.Feishu.Secret = strings.TrimSpace(*secret)
	}
	ag := agent.New(cfg, *cfgPath)
	if err := ag.TestFeishu(context.Background()); err != nil {
		log.Fatalf("测试发送失败: %v", err)
	}
	fmt.Println("✅ 飞书群测试卡片发送成功！")
}

func runTrigger(args []string) {
	cfg, _ := config.Load(config.DefaultPath())
	repoPath := ""
	if len(args) > 0 {
		repoPath, _ = filepath.Abs(args[0])
	}
	body, _ := json.Marshal(map[string]string{"repo_path": repoPath})
	resp, err := http.Post("http://"+cfg.LocalAPIAddr+"/api/v1/trigger/commit", "application/json", bytes.NewReader(body))
	if err != nil {
		log.Fatalf("连接本机 MeshBot 失败 (%s): %v", cfg.LocalAPIAddr, err)
	}
	defer resp.Body.Close()
	fmt.Println("已触发 MeshBot 自检与全员冲突检测。")
}

func runDiscover() {
	fmt.Println("正在扫描局域网 MeshBot Hub（UDP :19819）...")
	ann, err := discovery.Discover(context.Background(), 2500*time.Millisecond)
	if err != nil {
		log.Fatalf("%v", err)
	}
	fmt.Printf("✅ 发现内网 Hub:\n  地址: %s\n  节点: %s (%s)\n", ann.HubURL, ann.HubName, ann.Hostname)
}

func runMCP(args []string) {
	fs := flag.NewFlagSet("mcp", flag.ExitOnError)
	cfgPath := fs.String("config", config.DefaultPath(), "配置文件路径")
	_ = fs.Parse(args)

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatalf("加载配置失败: %v", err)
	}
	srv := mcp.NewServer(cfg.LocalAPIAddr, cfg.HubURL)
	if err := srv.ServeStdio(context.Background()); err != nil {
		log.Fatalf("MCP stdio server error: %v", err)
	}
}

func runYunxiao(args []string) {
	if len(args) == 0 {
		fmt.Println("用法:\n  mesh-bot yunxiao repos [--search 关键词]\n  mesh-bot yunxiao branches <yunxiao-repo-id>")
		return
	}
	cfg, _ := config.Load(config.DefaultPath())
	client := yunxiao.NewClient(cfg.Yunxiao)
	ctx := context.Background()

	switch args[0] {
	case "repos":
		fs := flag.NewFlagSet("yunxiao repos", flag.ExitOnError)
		search := fs.String("search", "", "按仓库名/路径模糊搜索")
		_ = fs.Parse(args[1:])
		repos, err := client.ListRepositories(ctx, *search, 30)
		if err != nil {
			log.Fatalf("查询云效仓库失败: %v", err)
		}
		for _, r := range repos {
			local := "未克隆"
			if r.LocalPath != "" {
				local = "已克隆: " + r.LocalPath
			}
			fmt.Printf("  [%d] %-24s  %s\n", r.ID, r.Name, local)
		}
	case "branches":
		if len(args) < 2 {
			log.Fatalf("请传入云效仓库 ID，例如: mesh-bot yunxiao branches 6002372")
		}
		var repoID int64
		if _, err := fmt.Sscanf(args[1], "%d", &repoID); err != nil || repoID <= 0 {
			log.Fatalf("无效的仓库 ID: %s", args[1])
		}
		branches, err := client.ListBranches(ctx, repoID, 10)
		if err != nil {
			log.Fatalf("查询云效分支失败: %v", err)
		}
		for _, b := range branches {
			fmt.Printf("  %-36s  %s  %-10s  %s\n", b.Name, b.Commit.ShortID, b.Commit.AuthorName, b.Commit.Title)
		}
	case "issues":
		fs := flag.NewFlagSet("yunxiao issues", flag.ExitOnError)
		search := fs.String("search", "", "按工作项标题模糊搜索")
		_ = fs.Parse(args[1:])
		items, err := client.SearchWorkItems(ctx, *search, 20)
		if err != nil {
			log.Fatalf("查询云效工作项失败: %v", err)
		}
		for _, it := range items {
			fmt.Printf("  %-10s  [%-6s]  %-8s  %-6s  %s\n", it.SerialNumber, it.WorkitemType.Name, it.Status.DisplayName, it.AssignedTo.Name, it.Subject)
		}
	default:
		log.Fatalf("未知 yunxiao 子命令: %s", args[0])
	}
}

func runUpdate() {
	res, err := updater.Check(context.Background())
	if err != nil {
		log.Fatalf("检查更新失败: %v", err)
	}
	fmt.Println(res.Summary)
	if !res.HasUpdate {
		return
	}
	fmt.Println("正在拉取并重新编译 MeshBot.app...")
	if err := updater.ApplyAndScheduleRestart(context.Background()); err != nil {
		log.Fatalf("更新失败: %v", err)
	}
	fmt.Println("✅ 更新完成，正在启动新版 MeshBot.app")
}

func runStatus(args []string) {
	cfg, _ := config.Load(config.DefaultPath())
	resp, err := http.Get("http://" + cfg.LocalAPIAddr + "/api/v1/state")
	if err != nil {
		// Fallback to Hub directly
		resp, err = http.Get(strings.TrimRight(cfg.HubURL, "/") + "/api/v1/state")
		if err != nil {
			log.Fatalf("无法获取状态: %v", err)
		}
	}
	defer resp.Body.Close()
	var st protocol.HubState
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		log.Fatalf("解析状态失败: %v", err)
	}

	fmt.Printf("Hub: %s (connected=%v)\n", cfg.HubURL, st.Connected)
	fmt.Printf("\n在线队友 (%d):\n", len(st.Peers))
	for _, p := range st.Peers {
		icon := "⚪"
		if p.Online {
			icon = "🟢"
		}
		fmt.Printf("  %s %s (%s) [AI: %s]\n", icon, p.DisplayName, p.Hostname, p.AIProvider)
		for _, r := range p.Repos {
			fmt.Printf("     └─ %s @ %s (dirty=%v, files=%d)\n", r.RepoName, r.Branch, r.IsDirty, len(r.ChangedFiles))
		}
	}
	fmt.Printf("\n最近跨人冲突检测 (%d):\n", len(st.Conflicts))
	for _, c := range st.Conflicts {
		fmt.Printf("  [%s] %s ↔ %s (%s): %s\n", c.Status, c.SourceName, c.TargetName, c.RepoName, c.Summary)
	}
	fmt.Printf("\n最近代码自检 (%d):\n", len(st.Reviews))
	for _, r := range st.Reviews {
		fmt.Printf("  [%s] %s (%s @ %s): %s\n", r.Status, r.DisplayName, r.RepoName, r.Branch, r.Summary)
	}
}

func acquireSingleInstanceLock(dir string) (*os.File, bool) {
	if dir == "" {
		dir = filepath.Dir(config.DefaultPath())
	}
	_ = os.MkdirAll(dir, 0o755)
	f, err := os.OpenFile(filepath.Join(dir, "app.lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, true
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, false
	}
	_ = f.Truncate(0)
	_, _ = f.Seek(0, 0)
	_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
	return f, true
}

// runInbox checks MeshBot's local API for unread Feishu group messages relevant to the current
// working directory & git branch. Designed for Claude Code / Codex PostToolUse hooks (<10ms, zero noise when empty).
func runInbox(args []string) {
	fs := flag.NewFlagSet("inbox", flag.ContinueOnError)
	repoDir := fs.String("repo", "", "Working directory / git repo path (defaults to hook stdin cwd or $PWD)")
	sessionID := fs.String("session", "", "Optional Agent session_id (defaults to hook stdin session_id)")
	issueKey := fs.String("issue", "", "Optional Yunxiao issue key (e.g. UVUN-1901)")
	markRead := fs.Bool("mark-read", true, "Mark returned messages as delivered for this session")
	_ = fs.Parse(args)

	// Non-blocking read of optional hook JSON payload from stdin (Claude Code / Codex pass {cwd, session_id, hook_event_name})
	isHookInvocation := false
	hookEventName := "PostToolUse"
	if stat, err := os.Stdin.Stat(); err == nil && (stat.Mode()&os.ModeCharDevice) == 0 {
		done := make(chan []byte, 1)
		go func() {
			var buf bytes.Buffer
			_, _ = buf.ReadFrom(os.Stdin)
			done <- buf.Bytes()
		}()
		select {
		case raw := <-done:
			var hookIn struct {
				CWD           string `json:"cwd"`
				SessionID     string `json:"session_id"`
				HookEventName string `json:"hook_event_name"`
			}
			if json.Unmarshal(raw, &hookIn) == nil && (hookIn.CWD != "" || hookIn.SessionID != "" || hookIn.HookEventName != "") {
				isHookInvocation = true
				if strings.TrimSpace(hookIn.HookEventName) != "" {
					hookEventName = strings.TrimSpace(hookIn.HookEventName)
				}
				if *repoDir == "" && strings.TrimSpace(hookIn.CWD) != "" {
					*repoDir = strings.TrimSpace(hookIn.CWD)
				}
				if *sessionID == "" && strings.TrimSpace(hookIn.SessionID) != "" {
					*sessionID = strings.TrimSpace(hookIn.SessionID)
				}
			}
		case <-time.After(150 * time.Millisecond):
		}
	}
	if *repoDir == "" {
		*repoDir, _ = os.Getwd()
	}

	// Best-effort fast git branch lookup (500ms cap)
	branch := ""
	if *repoDir != "" {
		gCtx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		out, err := exec.CommandContext(gCtx, "git", "-C", *repoDir, "rev-parse", "--abbrev-ref", "HEAD").Output()
		cancel()
		if err == nil {
			branch = strings.TrimSpace(string(out))
		}
	}

	cfg, _ := config.Load(config.DefaultPath())
	localAddr := "127.0.0.1:19820"
	if cfg != nil && strings.TrimSpace(cfg.LocalAPIAddr) != "" {
		localAddr = strings.TrimSpace(cfg.LocalAPIAddr)
	}
	if !strings.HasPrefix(localAddr, "http://") && !strings.HasPrefix(localAddr, "https://") {
		localAddr = "http://" + localAddr
	}

	q := url.Values{}
	if *repoDir != "" {
		q.Set("repo", *repoDir)
	}
	if branch != "" {
		q.Set("branch", branch)
	}
	if *issueKey != "" {
		q.Set("issue", *issueKey)
	}
	if *sessionID != "" {
		q.Set("session", *sessionID)
	}
	if *markRead {
		q.Set("mark_read", "true")
	}

	client := &http.Client{Timeout: 1200 * time.Millisecond}
	resp, err := client.Get(strings.TrimRight(localAddr, "/") + "/api/v1/inbox?" + q.Encode())
	if err != nil {
		return
	}
	defer resp.Body.Close()
	var inbox struct {
		Count    int    `json:"count"`
		IssueKey string `json:"issue_key"`
		Messages []struct {
			Sender    string   `json:"sender"`
			Text      string   `json:"text"`
			CreatedAt string   `json:"created_at"`
			Mentions  []string `json:"mentions"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&inbox); err != nil || inbox.Count == 0 {
		return
	}

	tag := inbox.IssueKey
	if tag == "" {
		tag = "当前任务"
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "[MeshBot 飞书群实时新反馈 · %s（共 %d 条，请先核对同事最新口径再继续）]\n", tag, inbox.Count)
	for _, m := range inbox.Messages {
		fmt.Fprintf(&sb, "- [%s] %s: %s\n", m.CreatedAt, m.Sender, m.Text)
	}
	if isHookInvocation {
		// Claude Code & Codex official JSON format for injecting context directly into the active turn
		payload := map[string]any{
			"hookSpecificOutput": map[string]any{
				"hookEventName":     hookEventName,
				"additionalContext": strings.TrimSpace(sb.String()),
			},
		}
		_ = json.NewEncoder(os.Stdout).Encode(payload)
		return
	}
	fmt.Print("\n" + sb.String())
}
