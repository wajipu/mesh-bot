package trayapp

import (
	"context"
	"fmt"
	"log"
	"net"
	"os/exec"
	"runtime"
	"strings"
	"sync"

	"github.com/egoist/mygo"

	"mesh-bot/internal/agent"
	"mesh-bot/internal/config"
	"mesh-bot/internal/protocol"
)

// Run launches the pure-Go MyGo macOS status bar application backed by the given Agent.
// Must be called from main() on the main thread.
func Run(ctx context.Context, ag *agent.Agent) error {
	mygo.App.SetName("MeshBot")
	mygo.App.SetActivationPolicy("accessory")

	var (
		mu   sync.Mutex
		tray *mygo.Tray
	)

	refreshUI := func(st protocol.HubState, notif *protocol.Notification) {
		mu.Lock()
		t := tray
		mu.Unlock()
		if t == nil {
			return
		}

		title, tooltip := buildTrayBadge(st)
		t.SetTitle(title)
		t.SetToolTip(tooltip)
		t.SetMenu(buildMenu(ctx, ag, st))

		if notif != nil {
			go sendDesktopNotification(notif)
		}
	}

	ag.SetUpdateHandler(refreshUI)

	mygo.App.WhenReady(func() {
		if err := ag.Start(ctx); err != nil {
			log.Printf("[trayapp] agent start error: %v", err)
		}

		t, err := mygo.NewTray(mygo.TrayOptions{
			ID:      "mesh-bot-status",
			Title:   "🤖 MeshBot",
			ToolTip: "MeshBot 内网多人协同评审",
			Menu:    buildMenu(ctx, ag, ag.State()),
		})
		if err != nil {
			log.Printf("[trayapp] create tray failed: %v", err)
			return
		}
		mu.Lock()
		tray = t
		mu.Unlock()

		refreshUI(ag.State(), nil)
	})

	mygo.App.OnQuit(func() {
		ag.Stop()
	})

	return mygo.App.Run()
}

func sendDesktopNotification(notif *protocol.Notification) {
	n := mygo.NewNotification(mygo.NotificationOptions{
		ID:       notif.ID,
		Title:    notif.Title,
		Subtitle: notif.Subtitle,
		Body:     notif.Body,
	})
	if err := n.Show(); err != nil {
		log.Printf("[trayapp] native notification failed (%v), falling back to osascript", err)
		if runtime.GOOS == "darwin" {
			script := fmt.Sprintf(`display notification %q with title %q subtitle %q sound name "Glass"`,
				notif.Body, notif.Title, notif.Subtitle)
			_ = exec.Command("osascript", "-e", script).Run()
		}
	}
}

func buildTrayBadge(st protocol.HubState) (string, string) {
	if !st.Connected {
		return "⚪ 离线", "MeshBot 未连接到内网 Hub"
	}
	if st.Paused {
		return "⏸ 已暂停", "MeshBot 自动检测已暂停"
	}

	onlinePeers := 0
	for _, p := range st.Peers {
		if p.Online {
			onlinePeers++
		}
	}

	runningCount := 0
	conflictCount := 0
	for _, c := range latestConflictsPerPair(st.Conflicts) {
		switch c.Status {
		case protocol.ConflictRunning:
			runningCount++
		case protocol.ConflictText, protocol.ConflictSemantic, protocol.ConflictBoth:
			conflictCount++
		}
	}
	for _, r := range st.Reviews {
		if r.Status == protocol.ReviewRunning {
			runningCount++
			break
		}
	}

	if conflictCount > 0 {
		return fmt.Sprintf("⚠️ %d冲突 · %d人", conflictCount, onlinePeers),
			fmt.Sprintf("MeshBot: %d 人在线，发现 %d 处跨人冲突", onlinePeers, conflictCount)
	}
	if runningCount > 0 {
		return fmt.Sprintf("🔄 检测中 · %d人", onlinePeers),
			fmt.Sprintf("MeshBot: %d 人在线，Bot 正在评审/检测冲突", onlinePeers)
	}
	return fmt.Sprintf("🟢 %d人在线", onlinePeers),
		fmt.Sprintf("MeshBot: %d 人在线，当前无冲突", onlinePeers)
}

func buildMenu(ctx context.Context, ag *agent.Agent, st protocol.HubState) *mygo.Menu {
	cfg := ag.Config()
	items := []*mygo.MenuItem{}

	// 1. Header status
	connBadge := "离线"
	connColor := "#8E8E93"
	if st.Connected {
		if st.Paused {
			connBadge = "已暂停"
			connColor = "#FF9500"
		} else {
			connBadge = "运行中"
			connColor = "#34C759"
		}
	}
	hubDesc := cfg.HubURL
	if cfg.EmbedHub {
		hubDesc = fmt.Sprintf("本机 Hub (%s)", guessLANAddress(cfg.HubListenAddr))
	}
	modelInfo := ag.ResolvedAIProvider()
	if cfg.ReviewModel != "" {
		modelInfo += "/" + cfg.ReviewModel
	}
	items = append(items, &mygo.MenuItem{
		Label:          fmt.Sprintf("🤖 %s 的 Bot", cfg.DisplayName),
		Subtitle:       fmt.Sprintf("%s · AI: %s", hubDesc, modelInfo),
		Badge:          connBadge,
		BadgeShape:     mygo.BadgeShapePill,
		BadgeColor:     connColor,
		BadgeTextColor: "#FFFFFF",
		Disabled:       true,
	})
	items = append(items, mygo.Separator())

	// 2. Online peers
	items = append(items, &mygo.MenuItem{
		Label:    fmt.Sprintf("👥 内网队友 (%d)", len(st.Peers)),
		Disabled: true,
	})
	if len(st.Peers) == 0 {
		items = append(items, &mygo.MenuItem{
			Label:    "暂无其他在线队友",
			Disabled: true,
		})
	} else {
		for _, p := range st.Peers {
			peer := p
			isMe := peer.PeerID == cfg.PeerID
			label := peer.DisplayName
			if isMe {
				label += " (我)"
			}
			subtitle := "暂无监听仓库"
			if len(peer.Repos) > 0 {
				r0 := peer.Repos[0]
				wip := ""
				if r0.IsDirty {
					wip = " · WIP"
				}
				subtitle = fmt.Sprintf("%s @ %s%s", r0.RepoName, r0.Branch, wip)
			}

			badge := "离线"
			badgeColor := "#8E8E93"
			if peer.Online {
				badge = "在线"
				badgeColor = "#34C759"
			}

			var sub []*mygo.MenuItem
			sub = append(sub, &mygo.MenuItem{
				Label:    fmt.Sprintf("主机: %s  |  AI: %s", peer.Hostname, emptyOr(peer.AIProvider, "未知")),
				Disabled: true,
			})
			for _, repo := range peer.Repos {
				filesDesc := fmt.Sprintf("%d 个改动文件", len(repo.ChangedFiles))
				if len(repo.ChangedFiles) > 0 {
					maxShow := 3
					if len(repo.ChangedFiles) < maxShow {
						maxShow = len(repo.ChangedFiles)
					}
					filesDesc = strings.Join(repo.ChangedFiles[:maxShow], ", ")
					if len(repo.ChangedFiles) > maxShow {
						filesDesc += fmt.Sprintf(" 等%d个文件", len(repo.ChangedFiles))
					}
				}
				sub = append(sub, &mygo.MenuItem{
					Label:    fmt.Sprintf("📦 %s @ %s", repo.RepoName, repo.Branch),
					Subtitle: filesDesc,
					Disabled: true,
				})
			}

			items = append(items, &mygo.MenuItem{
				Label:          label,
				Subtitle:       subtitle,
				Badge:          badge,
				BadgeShape:     mygo.BadgeShapePill,
				BadgeColor:     badgeColor,
				BadgeTextColor: "#FFFFFF",
				Submenu:        sub,
			})
		}
	}

	items = append(items, mygo.Separator())

	// 3. Cross-peer Conflict Radar
	latestConflicts := latestConflictsPerPair(st.Conflicts)
	items = append(items, &mygo.MenuItem{
		Label:    fmt.Sprintf("⚡ 跨人冲突雷达 (%d)", len(latestConflicts)),
		Disabled: true,
	})
	if len(latestConflicts) == 0 {
		items = append(items, &mygo.MenuItem{
			Label:    "暂无跨人冲突检测记录",
			Disabled: true,
		})
	} else {
		maxShow := 8
		if len(latestConflicts) < maxShow {
			maxShow = len(latestConflicts)
		}
		for _, c := range latestConflicts[:maxShow] {
			rep := c
			badge, color := conflictBadge(rep.Status)
			summaryLine := rep.Summary
			if rep.Status == protocol.ConflictRunning && rep.Stage != "" {
				summaryLine = rep.Stage
			}
			var sub []*mygo.MenuItem
			meta := fmt.Sprintf("仓库: %s (%s ↔ %s)", rep.RepoName, rep.SourceBranch, rep.TargetBranch)
			if rep.DurationMs > 0 {
				meta += fmt.Sprintf(" · %.1fs", float64(rep.DurationMs)/1000)
			}
			sub = append(sub, &mygo.MenuItem{
				Label:    meta,
				Subtitle: rep.Summary,
				Disabled: true,
			})
			if len(rep.TextConflicts) > 0 {
				sub = append(sub, mygo.Separator())
				sub = append(sub, &mygo.MenuItem{Label: "L1 文本合并冲突：", Disabled: true})
				for _, tc := range rep.TextConflicts {
					sub = append(sub, &mygo.MenuItem{
						Label:    "• " + tc.File,
						Subtitle: tc.Reason,
						Disabled: true,
					})
				}
			}
			if len(rep.SemanticConflicts) > 0 {
				sub = append(sub, mygo.Separator())
				sub = append(sub, &mygo.MenuItem{Label: "L2 AI 语义/接口冲突：", Disabled: true})
				for _, sc := range rep.SemanticConflicts {
					sub = append(sub, &mygo.MenuItem{
						Label:    fmt.Sprintf("• [%s] %s", sc.Severity, sc.Title),
						Subtitle: sc.Detail,
						Disabled: true,
					})
				}
			}
			if rep.FixPrompt != "" {
				promptText := rep.FixPrompt
				sub = append(sub, mygo.Separator())
				sub = append(sub, &mygo.MenuItem{
					Label: "📋 复制修复指令给 AI Agent",
					Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
						mygo.Clipboard.WriteText(promptText)
					},
				})
			}

			items = append(items, &mygo.MenuItem{
				Label:          fmt.Sprintf("%s ↔ %s", rep.SourceName, rep.TargetName),
				Subtitle:       fmt.Sprintf("%s · %s", rep.RepoName, truncateStr(summaryLine, 42)),
				Badge:          badge,
				BadgeShape:     mygo.BadgeShapePill,
				BadgeColor:     color,
				BadgeTextColor: "#FFFFFF",
				Submenu:        sub,
			})
		}
	}

	items = append(items, mygo.Separator())

	// 4. Self-Review Reports
	items = append(items, &mygo.MenuItem{
		Label:    fmt.Sprintf("📝 Bot 代码自检 (%d)", len(st.Reviews)),
		Disabled: true,
	})
	if len(st.Reviews) == 0 {
		items = append(items, &mygo.MenuItem{
			Label:    "暂无自检记录（commit 后自动触发）",
			Disabled: true,
		})
	} else {
		maxShow := 6
		if len(st.Reviews) < maxShow {
			maxShow = len(st.Reviews)
		}
		for _, r := range st.Reviews[:maxShow] {
			rep := r
			badge, color := reviewBadge(rep.Status)
			summaryLine := rep.Summary
			if rep.Status == protocol.ReviewRunning && rep.Stage != "" {
				summaryLine = rep.Stage
			}
			var sub []*mygo.MenuItem
			meta := fmt.Sprintf("%s @ %s (%s)", rep.RepoName, rep.Branch, rep.Provider)
			if rep.DurationMs > 0 {
				meta += fmt.Sprintf(" · %.1fs", float64(rep.DurationMs)/1000)
			}
			sub = append(sub, &mygo.MenuItem{
				Label:    meta,
				Subtitle: rep.Summary,
				Disabled: true,
			})
			for _, f := range rep.Findings {
				sub = append(sub, &mygo.MenuItem{
					Label:    fmt.Sprintf("• [%s] %s", f.Severity, f.Title),
					Subtitle: f.Detail,
					Disabled: true,
				})
			}
			if rep.FixPrompt != "" {
				promptText := rep.FixPrompt
				sub = append(sub, mygo.Separator())
				sub = append(sub, &mygo.MenuItem{
					Label: "📋 复制修复指令给 AI Agent",
					Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
						mygo.Clipboard.WriteText(promptText)
					},
				})
			}
			items = append(items, &mygo.MenuItem{
				Label:          fmt.Sprintf("%s · %s", rep.DisplayName, rep.RepoName),
				Subtitle:       truncateStr(summaryLine, 42),
				Badge:          badge,
				BadgeShape:     mygo.BadgeShapePill,
				BadgeColor:     color,
				BadgeTextColor: "#FFFFFF",
				Submenu:        sub,
			})
		}
	}

	items = append(items, mygo.Separator())

	// 5. Watched Repos Management (only explicitly configured projects are monitored)
	var repoSub []*mygo.MenuItem
	repoSub = append(repoSub, &mygo.MenuItem{
		Label: "➕ 添加本地 Git 项目...",
		Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
			go func() {
				paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
					Title:       "选择要监听的 Git 项目目录",
					Directory:   true,
					Multiple:    false,
					ButtonLabel: "添加监听",
				})
				if err != nil || len(paths) == 0 {
					return
				}
				if _, err := ag.AddRepo(ctx, paths[0], true); err != nil {
					mygo.Dialog.Error("添加项目失败", err.Error())
				}
			}()
		},
	})
	enabledRepos := 0
	if len(cfg.Repos) > 0 {
		repoSub = append(repoSub, mygo.Separator())
		for _, r := range cfg.Repos {
			rc := r
			isOn := rc.IsEnabled()
			if isOn {
				enabledRepos++
			}
			badge := "已停用"
			badgeColor := "#8E8E93"
			if isOn {
				badge = "监听中"
				badgeColor = "#34C759"
			}
			repoSub = append(repoSub, &mygo.MenuItem{
				Label:          fmt.Sprintf("📦 %s", emptyOr(rc.Name, rc.Path)),
				Subtitle:       rc.Path,
				Badge:          badge,
				BadgeShape:     mygo.BadgeShapePill,
				BadgeColor:     badgeColor,
				BadgeTextColor: "#FFFFFF",
				Submenu: []*mygo.MenuItem{
					{
						Label:    "启用该项目监听",
						Type:     mygo.MenuItemCheckbox,
						Checked:  isOn,
						KeepOpen: true,
						Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
							ag.ToggleRepoEnabled(rc.Path)
						},
					},
					{
						Label: "🔍 立即扫描并自检",
						Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
							go ag.ScanAndPublishRepo(ctx, rc, true)
						},
					},
					mygo.Separator(),
					{
						Label: "🗑 移除监听",
						Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
							go ag.RemoveRepo(rc.Path)
						},
					},
				},
			})
		}
	}

	// AI CLI Selector (matching koklam-pr-bot's full local CLI matrix)
	aiOptions := []string{"auto", "codex", "claude", "agy", "pi", "opencode", "gemini", "mock", "disabled"}
	var aiSub []*mygo.MenuItem
	for _, opt := range aiOptions {
		provider := opt
		aiSub = append(aiSub, &mygo.MenuItem{
			Label:    provider,
			Type:     mygo.MenuItemCheckbox,
			Checked:  cfg.AICLI == provider,
			KeepOpen: true,
			Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
				ag.SetAICLI(provider)
			},
		})
	}

	// Recent Logs submenu
	var logSub []*mygo.MenuItem
	if len(st.Logs) == 0 {
		logSub = append(logSub, &mygo.MenuItem{Label: "暂无日志", Disabled: true})
	} else {
		maxLogs := 15
		if len(st.Logs) < maxLogs {
			maxLogs = len(st.Logs)
		}
		for _, line := range st.Logs[:maxLogs] {
			logSub = append(logSub, &mygo.MenuItem{
				Label:    truncateStr(line, 70),
				Disabled: true,
			})
		}
		allLogs := strings.Join(st.Logs, "\n")
		logSub = append(logSub, mygo.Separator(), &mygo.MenuItem{
			Label: "📋 复制全部运行日志",
			Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
				mygo.Clipboard.WriteText(allLogs)
			},
		})
	}

	pauseLabel := "⏸ 暂停自动检测"
	if st.Paused {
		pauseLabel = "▶️ 恢复自动检测"
	}

	// Processing policy submenu (toggleable without closing menu)
	policySub := []*mygo.MenuItem{
		{
			Label:    "自动单人代码自检 (auto_self_review)",
			Type:     mygo.MenuItemCheckbox,
			Checked:  cfg.AutoSelfReview,
			KeepOpen: true,
			Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
				ag.UpdatePolicy(func(c *config.Config) { c.AutoSelfReview = !c.AutoSelfReview })
			},
		},
		{
			Label:    "自动护盘跨人冲突检测 (auto_guard_check)",
			Type:     mygo.MenuItemCheckbox,
			Checked:  cfg.AutoGuardCheck,
			KeepOpen: true,
			Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
				ag.UpdatePolicy(func(c *config.Config) { c.AutoGuardCheck = !c.AutoGuardCheck })
			},
		},
		{
			Label:    "L2 AI 语义/接口冲突分析 (auto_semantic_check)",
			Type:     mygo.MenuItemCheckbox,
			Checked:  cfg.AutoSemanticCheck,
			KeepOpen: true,
			Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
				ag.UpdatePolicy(func(c *config.Config) { c.AutoSemanticCheck = !c.AutoSemanticCheck })
			},
		},
		{
			Label:    fmt.Sprintf("监听未提交 WIP 改动 (防抖 %ds)", cfg.WIPDebounceSec),
			Type:     mygo.MenuItemCheckbox,
			Checked:  cfg.EnableWIPWatch,
			KeepOpen: true,
			Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
				ag.UpdatePolicy(func(c *config.Config) { c.EnableWIPWatch = !c.EnableWIPWatch })
			},
		},
		{
			Label:    "飞书群推送多人协调 (冲突 / 需拍板)",
			Type:     mygo.MenuItemCheckbox,
			Checked:  cfg.Feishu.Enabled,
			KeepOpen: true,
			Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
				ag.UpdatePolicy(func(c *config.Config) { c.Feishu.Enabled = !c.Feishu.Enabled })
			},
		},
		{
			Label: "🔔 测试本机桌面通知",
			Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
				go sendDesktopNotification(&protocol.Notification{
					ID:       "test-local",
					Title:    "🔔 MeshBot 本机提醒正常",
					Subtitle: "状态栏通知测试",
					Body:     "单人自检与跨人冲突提醒都会在这里弹出",
				})
			},
		},
		{
			Label: "📨 测试飞书群 Webhook 通知",
			Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
				go func() {
					if err := ag.TestFeishu(ctx); err != nil {
						mygo.Dialog.Error("飞书群通知测试失败", err.Error())
					} else {
						_ = mygo.NewNotification(mygo.NotificationOptions{
							Title: "✅ 飞书群测试卡片已发送",
							Body:  "请在飞书群中查收 MeshBot 卡片",
						}).Show()
					}
				}()
			},
		},
		mygo.Separator(),
		{
			Label:    fmt.Sprintf("并发上限: %d · 超时: %ds · Diff上限: %d字符", cfg.Concurrency, cfg.AITimeoutSec, cfg.MaxDiffChars),
			Disabled: true,
		},
		{
			Label: "📄 打开配置文件 (~/.mesh-bot/config.json)",
			Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
				_ = mygo.Shell.OpenPath(ag.ConfigPath())
			},
		},
	}

	items = append(items,
		&mygo.MenuItem{
			Label: "🔍 立即自检并全员冲突检测",
			Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
				go func() {
					ag.TriggerAllReviews(ctx)
					_ = ag.TriggerCheckAll(ctx)
				}()
			},
		},
		&mygo.MenuItem{
			Label:    pauseLabel,
			KeepOpen: true,
			Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
				ag.SetPaused(!st.Paused)
			},
		},
		&mygo.MenuItem{
			Label:   "⚙️ 处理策略与过滤配置",
			Submenu: policySub,
		},
		&mygo.MenuItem{
			Label:   fmt.Sprintf("📁 监听项目 (%d/%d)", enabledRepos, len(cfg.Repos)),
			Submenu: repoSub,
		},
		&mygo.MenuItem{
			Label:   fmt.Sprintf("🧠 本地 AI CLI (%s → %s)", cfg.AICLI, ag.ResolvedAIProvider()),
			Submenu: aiSub,
		},
		&mygo.MenuItem{
			Label:   fmt.Sprintf("📜 最近运行日志 (%d)", len(st.Logs)),
			Submenu: logSub,
		},
		&mygo.MenuItem{
			Label: "📥 复用 koklam-pr-bot 的 AI 参数配置",
			Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
				go func() {
					if _, err := ag.ImportFromKoklam(ctx, false); err != nil {
						mygo.Dialog.Error("读取 koklam-pr-bot 配置失败", err.Error())
					}
				}()
			},
		},
		&mygo.MenuItem{
			Label: "📋 复制内网 Hub 连接地址",
			Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
				addr := cfg.HubURL
				if cfg.EmbedHub {
					addr = "http://" + guessLANAddress(cfg.HubListenAddr)
				}
				mygo.Clipboard.WriteText(addr)
			},
		},
		mygo.Separator(),
		&mygo.MenuItem{
			Label: "退出 MeshBot",
			Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
				mygo.App.Quit()
			},
		},
	)

	return mygo.NewMenu(items)
}

func latestConflictsPerPair(list []protocol.ConflictReport) []protocol.ConflictReport {
	seen := make(map[string]bool)
	var out []protocol.ConflictReport
	for _, c := range list {
		key := c.RepoID + "|" + c.SourcePeerID + "|" + c.TargetPeerID
		if !seen[key] {
			seen[key] = true
			out = append(out, c)
		}
	}
	return out
}

func conflictBadge(s protocol.ConflictStatus) (string, string) {
	switch s {
	case protocol.ConflictRunning:
		return "检测中", "#0A84FF"
	case protocol.ConflictClean:
		return "无冲突", "#34C759"
	case protocol.ConflictText:
		return "文本冲突", "#FF3B30"
	case protocol.ConflictSemantic:
		return "语义冲突", "#FF9500"
	case protocol.ConflictBoth:
		return "双重冲突", "#FF3B30"
	default:
		return "异常", "#8E8E93"
	}
}

func reviewBadge(s protocol.ReviewStatus) (string, string) {
	switch s {
	case protocol.ReviewRunning:
		return "审查中", "#0A84FF"
	case protocol.ReviewPass:
		return "通过", "#34C759"
	case protocol.ReviewWarn:
		return "有建议", "#FF9500"
	case protocol.ReviewIssues:
		return "需修改", "#FF3B30"
	case protocol.ReviewNeedsDecision:
		return "需拍板", "#AF52DE"
	default:
		return "异常", "#8E8E93"
	}
}

func truncateStr(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "…"
}

func emptyOr(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}

func guessLANAddress(listenAddr string) string {
	_, port, err := net.SplitHostPort(listenAddr)
	if err != nil || port == "" {
		port = "19810"
	}
	ifaces, err := net.Interfaces()
	if err == nil {
		for _, iface := range ifaces {
			if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
				continue
			}
			addrs, _ := iface.Addrs()
			for _, addr := range addrs {
				if ipnet, ok := addr.(*net.IPNet); ok && ipnet.IP.To4() != nil {
					return net.JoinHostPort(ipnet.IP.String(), port)
				}
			}
		}
	}
	return "127.0.0.1:" + port
}
