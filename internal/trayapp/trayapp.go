package trayapp

import (
	"context"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"mesh-bot/internal/agent"
	"mesh-bot/internal/bootstrap"
	"mesh-bot/internal/config"
	"mesh-bot/internal/protocol"
	"mesh-bot/internal/updater"
	"mesh-bot/internal/yunxiao"
)

type appUI struct {
	ctx    context.Context
	ag     *agent.Agent
	flyout *mygo.Window

	mu            sync.RWMutex
	state         protocol.HubState
	activeTab       int // 0: 看板, 1: 项目, 2: 工单, 3: 日志, 4: 设置
	selPeerID       string
	pokeCount       int
	modelDraft    string
	modelInit     bool
	checkingUpd     bool
	applyingUpd     bool
	updateRes       *updater.CheckResult
	updateErr       string
	updateDismissed string
	yxPickerOpen  bool
	yxSearch      string
	yxLoading     bool
	yxErr         string
	yxRepos       []yunxiao.Repository
	yxBranchRepo    int64
	yxBranchLoad    bool
	yxBranches      []yunxiao.Branch
	yxCollapsedGrp  map[string]bool
	yxSelBranch     string
	yxCommitsLoad   bool
	yxCommits       []yunxiao.CommitInfo
	yxIssuesSearch   string
	yxIssuesLoad     bool
	yxIssuesErr      string
	yxIssues         []yunxiao.WorkItem
	yxIssuesShowAll  bool
	yxStageIssues    []yunxiao.WorkItem
	yxBoardSyncing   bool
	identity         agent.UserIdentity
	stageFilterDraft  string
	stageFilterInit   bool
	stageChatDraft    string
	stageChatInit     bool
	lastSyncedStage   string
	forceUpdTriggered bool
	expandedTasks     map[string]bool
	toastText         string
	toastExp          time.Time
	onQuit            func()
}

// Run launches the pure-Go MyGo macOS status bar Popover application backed by the given Agent.
// Must be called from main() on the main thread.
func Run(ctx context.Context, ag *agent.Agent) error {
	mygo.App.SetName("MeshBot")
	mygo.App.SetActivationPolicy("accessory")
	// Keep status bar app alive when the popover hides/closes
	mygo.App.OnWindowAllClosed(func() {})

	viewModel := &appUI{
		ctx:   ctx,
		ag:    ag,
		state: ag.State(),
	}

	var (
		trayMu   sync.Mutex
		tray     *mygo.Tray
		lastMood MascotMood = -1
		quitting bool
	)
	quitApp := func() {
		trayMu.Lock()
		if quitting {
			trayMu.Unlock()
			return
		}
		quitting = true
		trayMu.Unlock()
		go func() {
			ag.Stop()
			os.Exit(0)
		}()
		mygo.App.Quit()
	}
	viewModel.onQuit = quitApp

	refreshUI := func(st protocol.HubState, notif *protocol.Notification) {
		viewModel.mu.Lock()
		viewModel.state = st
		fly := viewModel.flyout
		var syncedStage string
		var triggerForceUpdate bool
		if st.TeamSettings != nil {
			if sf := strings.TrimSpace(st.TeamSettings.StageFilter); sf != "" && sf != viewModel.lastSyncedStage {
				viewModel.lastSyncedStage = sf
				viewModel.stageFilterDraft = sf
				viewModel.stageFilterInit = true
				viewModel.yxIssues = nil
				syncedStage = sf
			}
			// Hub-enforced silent auto-update for prebuilt Release clients (never auto-rebuilds dev source repo)
			if mv := strings.TrimSpace(st.TeamSettings.MinVersion); mv != "" &&
				!viewModel.forceUpdTriggered &&
				updater.ResolveRepoDir() == "" &&
				updater.IsVersionOlder(updater.Version, mv) {
				viewModel.forceUpdTriggered = true
				triggerForceUpdate = true
			}
		}
		viewModel.mu.Unlock()
		if syncedStage != "" {
			go viewModel.syncIdentityAndIssues()
		}
		if triggerForceUpdate {
			go func() {
				sendDesktopNotification(&protocol.Notification{
					ID:       "force-update",
					Title:    "🔄 MeshBot 正在自动同步新版",
					Subtitle: "团队 Hub 强制版本对齐",
					Body:     "正在后台下载最新安装包并自动重启，无需手动操作",
				})
				viewModel.runApplyUpdate()
			}()
		}

		trayMu.Lock()
		t := tray
		mood := moodForState(st)
		moodChanged := mood != lastMood
		if t != nil && moodChanged {
			lastMood = mood
		}
		trayMu.Unlock()
		if t != nil {
			title, tooltip := buildTrayBadge(st)
			t.SetTitle(title)
			t.SetToolTip(tooltip)
			if moodChanged {
				_ = t.SetIcon(makeSmileyFramePNG(mood, 0), false)
			}
		}
		if fly != nil {
			fly.Invalidate()
		}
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
			ID:              "mesh-bot-status",
			Icon:            makeSmileyFramePNG(MoodHappy, 0),
			IconIsTemplate:  false,
			Title:           " 1",
			MonospacedTitle: true,
			ToolTip:         "MeshBot 内网多人协同评审",
		})
		if err != nil {
			log.Printf("[trayapp] create tray failed: %v", err)
			return
		}

		fly := mygo.NewFlyout(mygo.FlyoutOptions{
			Tray:         t,
			Placement:    mygo.PlacementBottom,
			Width:        760,
			Height:       620,
			Popover:      true,
			Focusable:    true,
			Hidden:       true,
			Shadow:       true,
			Vibrancy:     mygo.VibrancyMenu,
			CornerRadius: 12,
			Content:      ui.View(viewModel.render),
		})
		fly.OnClose(func(e *mygo.CloseEvent) {
			trayMu.Lock()
			q := quitting
			trayMu.Unlock()
			if q {
				return
			}
			e.PreventDefault()
			fly.Hide()
		})

		viewModel.mu.Lock()
		viewModel.flyout = fly
		viewModel.mu.Unlock()

		t.OnClick(func() {
			if fly.IsVisible() {
				fly.Hide()
			} else {
				fly.Invalidate()
				fly.Show()
			}
		})

		// Right-click provides a minimal native context menu
		t.OnRightClick(func() {
			t.SetMenu(mygo.NewMenu([]*mygo.MenuItem{
				{
					Label: "立即全员冲突检测",
					Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
						go func() {
							ag.TriggerAllReviews(ctx)
							_ = ag.TriggerCheckAll(ctx)
						}()
					},
				},
				{
					Label: "打开配置文件",
					Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
						_ = mygo.Shell.OpenPath(ag.ConfigPath())
					},
				},
				mygo.Separator(),
				{
					Label: "退出 MeshBot",
					Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
						quitApp()
					},
				},
			}))
			t.PopUpMenu()
			t.SetMenu(nil)
		})

		trayMu.Lock()
		tray = t
		trayMu.Unlock()

		// Live 1s ticker only refreshes elapsed timers when Popover is visible and tasks are running
		go func() {
			tk := time.NewTicker(1 * time.Second)
			defer tk.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-tk.C:
					viewModel.mu.RLock()
					st := viewModel.state
					f := viewModel.flyout
					viewModel.mu.RUnlock()
					if f != nil && f.IsVisible() && hasRunningTasks(st) {
						f.Invalidate()
					}
				}
			}
		}()

		// Animated menu bar mascot loop (like RunCat: blink / eye-scan / sweat / sleep bubble)
		go func() {
			frame := 0
			var prevIcon []byte
			tk := time.NewTicker(260 * time.Millisecond)
			defer tk.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-tk.C:
					viewModel.mu.RLock()
					st := viewModel.state
					viewModel.mu.RUnlock()
					mood := moodForState(st)
					// Slower cadence for sleepy breathing
					step := frame
					if mood == MoodSleepy {
						step = frame / 2
					}
					iconBytes := makeSmileyFramePNG(mood, step)
					frame++
					if len(iconBytes) > 0 && (len(prevIcon) == 0 || &iconBytes[0] != &prevIcon[0]) {
						prevIcon = iconBytes
						trayMu.Lock()
						tr := tray
						trayMu.Unlock()
						if tr != nil {
							_ = tr.SetIcon(iconBytes, false)
						}
					}
				}
			}
		}()

		// Auto-check updates silently on launch and every 30 minutes
		go func() {
			// Auto-install/update embedded Skill, MCP registration, and global rules on every launch/update
			if res := bootstrap.SyncAgentIntegrations(); res.SkillsUpdated > 0 || res.MCPUpdated > 0 || res.RulesUpdated > 0 {
				log.Printf("bootstrap synced: skills=%d mcp=%d rules=%d", res.SkillsUpdated, res.MCPUpdated, res.RulesUpdated)
			}
			// Immediately resolve local Git + Yunxiao identity and sync user's Yunxiao issues to Kanban
			viewModel.syncIdentityAndIssues()
			select {
			case <-ctx.Done():
				return
			case <-time.After(3 * time.Second):
				viewModel.runUpdateCheck(false)
			}
			tk := time.NewTicker(30 * time.Minute)
			defer tk.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-tk.C:
					viewModel.runUpdateCheck(false)
				}
			}
		}()

		refreshUI(ag.State(), nil)
	})

	mygo.App.OnQuit(func() {
		ag.Stop()
	})

	return mygo.App.Run()
}

func (u *appUI) runUpdateCheck(showToast bool) {
	u.mu.Lock()
	if u.checkingUpd || u.applyingUpd {
		u.mu.Unlock()
		return
	}
	u.checkingUpd = true
	u.updateErr = ""
	fly := u.flyout
	u.mu.Unlock()
	if fly != nil {
		fly.Invalidate()
	}

	res, err := updater.Check(u.ctx)
	u.mu.Lock()
	u.checkingUpd = false
	if err != nil {
		u.updateErr = err.Error()
	} else {
		u.updateRes = res
	}
	f := u.flyout
	u.mu.Unlock()
	if f != nil {
		f.Invalidate()
	}
	if err == nil && res.HasUpdate && res.Mode == "release" && updater.ResolveRepoDir() == "" {
		// Auto-apply Release updates silently in background so teammates stay on the latest version without manual clicks
		u.mu.Lock()
		already := u.forceUpdTriggered
		u.forceUpdTriggered = true
		u.mu.Unlock()
		if !already {
			go func(ver string) {
				sendDesktopNotification(&protocol.Notification{
					ID:       "auto-update",
					Title:    "🔄 MeshBot 发现新版 " + ver,
					Subtitle: "正在后台静默升级并自动重启",
					Body:     "升级完成后会自动同步最新 Skill、MCP 与团队规则",
				})
				u.runApplyUpdate()
			}(res.LatestVersion)
			return
		}
	}
	if !showToast {
		return
	}
	if err != nil {
		u.showToast("检查更新失败")
	} else if res.HasUpdate {
		u.showToast("发现新版本 " + res.LatestCommit)
	} else {
		u.showToast("当前已是最新版本")
	}
}

func (u *appUI) runApplyUpdate() {
	u.mu.Lock()
	if u.applyingUpd {
		u.mu.Unlock()
		return
	}
	u.applyingUpd = true
	u.updateErr = ""
	fly := u.flyout
	u.mu.Unlock()
	if fly != nil {
		fly.Invalidate()
	}

	go func() {
		if err := updater.ApplyAndScheduleRestart(u.ctx); err != nil {
			u.mu.Lock()
			u.applyingUpd = false
			u.updateErr = err.Error()
			f := u.flyout
			u.mu.Unlock()
			if f != nil {
				f.Invalidate()
			}
			u.showToast("更新失败: " + err.Error())
			return
		}
		mygo.App.Quit()
	}()
}

func (u *appUI) showToast(msg string) {
	u.mu.Lock()
	u.toastText = msg
	u.toastExp = time.Now().Add(2500 * time.Millisecond)
	fly := u.flyout
	u.mu.Unlock()
	if fly != nil {
		fly.Invalidate()
	}
	go func(expected string) {
		time.Sleep(2600 * time.Millisecond)
		u.mu.Lock()
		if u.toastText == expected && time.Now().After(u.toastExp) {
			u.toastText = ""
			f := u.flyout
			u.mu.Unlock()
			if f != nil {
				f.Invalidate()
			}
			return
		}
		u.mu.Unlock()
	}(msg)
}

func (u *appUI) render(c *ui.Context) {
	th := c.Theme()
	u.mu.RLock()
	st := u.state
	toast := u.toastText
	if time.Now().After(u.toastExp) {
		toast = ""
	}
	u.mu.RUnlock()

	cfg := u.ag.Config()
	conflicts := latestConflictsPerPair(st.Conflicts)
	activeConflicts := 0
	for _, cp := range conflicts {
		if cp.Status == protocol.ConflictText || cp.Status == protocol.ConflictSemantic || cp.Status == protocol.ConflictBoth {
			activeConflicts++
		}
	}

	// Refined surface colors adapted cleanly to dark/light vibrancy
	cardBg := ui.RGBA(255, 255, 255, 0.055)
	cardBorder := ui.RGBA(255, 255, 255, 0.09)
	subtleBg := ui.RGBA(255, 255, 255, 0.04)
	if !th.Dark {
		cardBg = ui.RGBA(255, 255, 255, 0.72)
		cardBorder = ui.RGBA(0, 0, 0, 0.08)
		subtleBg = ui.RGBA(0, 0, 0, 0.035)
	}

	ui.Column(c).Fill().Children(func() {
		// ── Header (Trello-style: Brand + Member Avatar Stack + Actions) ──
		ui.Row(c).FillWidth().Padding(12, 16, 10, 16).AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(10).Children(func() {
			ui.Row(c).Gap(10).AlignItems(ui.Center).Children(func() {
				dotColor := statusDotColor(th, st)
				mascotFace := mascotEmoji(moodForState(st))
				if ui.Box(c).Padding(1, 4).Radius(6).Children(func() {
					ui.Text(c, mascotFace).FontSize(15)
				}).Clicked() {
					u.pokeMascot()
				}
				ui.Column(c).Gap(1).Children(func() {
					ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
						ui.Text(c, "MeshBot").FontSize(14.5).Bold().TextColor(th.Text)
						u.pill(c, statusLabel(st), dotColor, th.Dark)
					})
					hubText := cfg.HubURL
					if cfg.EmbedHub {
						hubText = "Hub " + guessLANAddress(cfg.HubListenAddr)
					}
					ui.Text(c, fmt.Sprintf("%s · %s", hubText, u.ag.ResolvedAIProvider())).
						FontSize(10.5).TextColor(th.TextMuted)
				})
				// Member Avatar Stack right in Header
				if len(st.Peers) > 0 {
					ui.Box(c).Width(1).Height(22).Background(cardBorder)
					u.renderAvatarStrip(c, th, st.Peers, cfg.PeerID, 5, true)
				}
			})

			ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
				if ui.Button(c, "重检").Clicked() {
					go func() {
						u.ag.TriggerAllReviews(u.ctx)
						_ = u.ag.TriggerCheckAll(u.ctx)
					}()
					u.showToast("已触发全员自检与冲突对比")
				}
				pauseTxt := "暂停"
				if st.Paused {
					pauseTxt = "恢复"
				}
				if ui.Button(c, pauseTxt).Clicked() {
					u.ag.SetPaused(!st.Paused)
					if !st.Paused {
						u.showToast("已暂停自动监听")
					} else {
						u.showToast("已恢复自动监听")
					}
				}
			})
		})

		// Selected peer inline detail strip when user clicks a header avatar
		if u.selPeerID != "" {
			for _, p := range st.Peers {
				if p.PeerID == u.selPeerID {
					statusTxt := "离线"
					dotColor := th.TextMuted
					if p.Online {
						statusTxt = "在线"
						dotColor = th.Success
					}
					repoDesc := "暂未监听项目"
					if len(p.Repos) > 0 {
						r0 := p.Repos[0]
						repoDesc = fmt.Sprintf("%s @ %s", r0.RepoName, r0.Branch)
						if r0.IsDirty {
							repoDesc += " · WIP"
						}
					}
					ui.Row(c).FillWidth().Padding(0, 16, 8, 16).Children(func() {
						ui.Row(c).FillWidth().Padding(5, 10).Radius(8).Background(subtleBg).Border(1, cardBorder).
							AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
							ui.Text(c, fmt.Sprintf("%s  ·  %s  ·  AI: %s", p.DisplayName, repoDesc, emptyOr(p.AIProvider, "未知"))).
								FontSize(11).TextColor(th.Text)
							u.pill(c, statusTxt, dotColor, th.Dark)
						})
					})
					break
				}
			}
		}

		// ── Segmented Navigation (5 clean tabs) ─────────────────
		boardTab := "看板"
		if activeConflicts > 0 {
			boardTab = fmt.Sprintf("看板 (%d冲突)", activeConflicts)
		}
		projTab := fmt.Sprintf("项目 (%d)", countEnabledRepos(cfg.Repos))
		ui.Box(c).FillWidth().Padding(0, 16, 10, 16).Children(func() {
			ui.Segmented(c, &u.activeTab, boardTab, projTab, "工单", "日志", "设置").FillWidth()
		})

		ui.Divider(c)

		// ── Global Update Banner (visible across ALL tabs when update is available) ──
		u.mu.RLock()
		gUpdRes := u.updateRes
		gApplying := u.applyingUpd
		gChecking := u.checkingUpd
		gDismissed := u.updateDismissed
		u.mu.RUnlock()
		if gUpdRes != nil && gUpdRes.HasUpdate && gDismissed != gUpdRes.LatestCommit {
			bannerBg := th.Warning
			bannerBg.A = 26
			bannerBorder := th.Warning
			bannerBorder.A = 80
			ui.Row(c).FillWidth().Padding(8, 16).Background(bannerBg).Border(1, bannerBorder).
				AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Children(func() {
				ui.Column(c).Gap(2).Grow(1).Children(func() {
					ui.Text(c, fmt.Sprintf("发现新版本 %s", gUpdRes.LatestCommit)).FontSize(12).Bold().TextColor(th.Text)
					ui.Text(c, truncateHead(gUpdRes.Summary, 68)).FontSize(10.5).TextColor(th.TextMuted)
				})
				ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
					btnLabel := "立即更新"
					if gApplying {
						btnLabel = "更新中..."
					}
					if ui.PrimaryButton(c, btnLabel).Clicked() && !gApplying {
						u.runApplyUpdate()
					}
					if !gApplying && ui.Button(c, "稍后").Clicked() {
						u.mu.Lock()
						u.updateDismissed = gUpdRes.LatestCommit
						u.mu.Unlock()
					}
				})
			})
		}

		// ── Body (Kanban uses fixed toolbar + independent per-column scrolling; other tabs scroll vertically) ──
		if u.activeTab == 0 {
			ui.Column(c).Grow(1).FillWidth().Padding(10, 16, 12, 16).Gap(10).Children(func() {
				u.renderKanbanTab(c, th, st, cfg, conflicts, cardBg, cardBorder, subtleBg)
			})
		} else {
			ui.Scroll(c).Grow(1).FillWidth().Children(func() {
				ui.Column(c).FillWidth().Padding(12, 16, 14, 16).Gap(12).Children(func() {
					switch u.activeTab {
					case 1:
						u.renderProjectsTab(c, th, st, cfg, cardBg, cardBorder, subtleBg)
					case 2:
						u.renderIssuesTab(c, th, cfg, cardBg, cardBorder, subtleBg)
					case 3:
						u.renderLogsTab(c, th, st, cardBg, cardBorder, subtleBg)
					case 4:
						u.renderSettingsTab(c, th, cfg, cardBg, cardBorder)
					}
				})
			})
		}

		// ── Footer ──────────────────────────────────────────────
		ui.Divider(c)
		ui.Row(c).FillWidth().Padding(8, 16, 10, 16).AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
			footerText := toast
			footerColor := th.Accent
			if footerText == "" {
				online := 0
				for _, p := range st.Peers {
					if p.Online {
						online++
					}
				}
				footerText = fmt.Sprintf("%d 位队友在线 · %d 个监听项目", online, countEnabledRepos(cfg.Repos))
				footerColor = th.TextMuted
			}
			ui.Text(c, footerText).FontSize(11).TextColor(footerColor)

			ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
				updBtn := "检查更新"
				if gChecking {
					updBtn = "检查中..."
				} else if gUpdRes != nil && gUpdRes.HasUpdate {
					updBtn = "有新版"
				}
				if ui.Button(c, updBtn).Clicked() && !gChecking && !gApplying {
					go u.runUpdateCheck(true)
				}
				if ui.Button(c, "复制地址").Clicked() {
					addr := cfg.HubURL
					if cfg.EmbedHub {
						addr = "http://" + guessLANAddress(cfg.HubListenAddr)
					}
					mygo.Clipboard.WriteText(addr)
					u.showToast("已复制 Hub 地址")
				}
				if ui.Button(c, "退出").Clicked() {
					if u.onQuit != nil {
						u.onQuit()
					} else {
						go func() {
							u.ag.Stop()
							os.Exit(0)
						}()
						mygo.App.Quit()
					}
				}
			})
		})
	})
}

type botReply struct {
	botOwner   string
	botTag     string // e.g. "codex" or "护盘"
	badgeText  string
	badgeColor ui.Color
	summary    string
	meta       string
	liveLines  []string
	reportID   string
	canAutoFix bool
	fixPrompt  string
	isRunning  bool
	isIssue    bool
	isPass     bool
	superseded bool
}

type taskCard struct {
	key         string
	issueKey    string
	issueTitle  string
	issueURL    string
	issueType   string
	issueStatus string
	isLinked    bool
	rawItem     *yunxiao.WorkItem
	repoID      string
	repoName    string
	branch      string
	members     []string
	commits        []protocol.CommitSummary
	replies        []botReply
	threadMessages []protocol.ThreadMessage
}

func (u *appUI) syncIdentityAndIssues() {
	u.mu.Lock()
	if u.yxBoardSyncing {
		u.mu.Unlock()
		return
	}
	u.yxBoardSyncing = true
	fly := u.flyout
	u.mu.Unlock()
	if fly != nil {
		fly.Invalidate()
	}

	id := u.ag.ResolveIdentity(u.ctx)
	stageFilter := u.ag.StageFilter()
	var stageItems []yunxiao.WorkItem
	if u.ag.YunxiaoAvailable() {
		if items, err := u.ag.SearchStageYunxiaoWorkItems(u.ctx, stageFilter); err == nil {
			stageItems = items
		}
	}

	u.mu.Lock()
	u.identity = id
	u.yxStageIssues = stageItems
	u.yxBoardSyncing = false
	f := u.flyout
	u.mu.Unlock()
	if f != nil {
		f.Invalidate()
	}
}

func buildAgentTaskPrompt(card *taskCard) string {
	var b strings.Builder
	fmt.Fprintf(&b, "请接手云效任务 %s：%s\n", card.issueKey, card.issueTitle)
	if card.issueURL != "" {
		fmt.Fprintf(&b, "云效工单：%s\n", card.issueURL)
	}
	fmt.Fprintf(&b, "\n请按以下流程执行：\n")
	fmt.Fprintf(&b, "1. 从最新主干切出以 `feat/%s-` 开头的独立开发分支（分支名必须带 %s 以便 MeshBot 自动归档到该任务卡）；\n", card.issueKey, card.issueKey)
	fmt.Fprintf(&b, "2. 若遇到前置分支未合流、跨人依赖阻塞或需团队拍板确认而暂停，立即调用 `mesh_update_issue_stage(workitem_id=%q, stage=\"已阻塞\", summary=\"<阻塞原因与需确认事项>\", sync_feishu=true)` 同步到云效和飞书研发群；\n", card.issueKey)
	fmt.Fprintf(&b, "3. 完成开发并自测通过后提交 commit，调用 `mesh-bot` MCP 的 `mesh_review_local(wait=true)` 触发审查并自动写入工单评论；\n")
	fmt.Fprintf(&b, "4. 若审查返回 `CHANGES_REQUESTED`，整理修复项给我；若全部 `PASS` 且无跨人冲突，调用 `mesh_create_mr` 向开发分支提 MR 后暂停等待人工合并。\n")
	return b.String()
}

func isBlockedStatus(status string) bool {
	return strings.Contains(status, "阻塞") || strings.Contains(strings.ToLower(status), "block")
}

func appendUniqueMember(list []string, name string) []string {
	name = strings.TrimSpace(name)
	if name == "" {
		return list
	}
	for _, existing := range list {
		if existing == name {
			return list
		}
	}
	return append(list, name)
}

func (u *appUI) renderKanbanTab(c *ui.Context, th *ui.Theme, st protocol.HubState, cfg config.Config, conflicts []protocol.ConflictReport, cardBg, cardBorder, subtleBg ui.Color) {
	taskMap := make(map[string]*taskCard)
	var taskOrder []string

	getOrCreate := func(key string) *taskCard {
		if tc, ok := taskMap[key]; ok {
			return tc
		}
		tc := &taskCard{key: key}
		taskMap[key] = tc
		taskOrder = append(taskOrder, key)
		return tc
	}

	// Lookup configured repo -> linked Yunxiao issue
	repoToCfg := make(map[string]config.RepoConfig)
	for _, r := range cfg.Repos {
		if r.RepoID != "" {
			repoToCfg[r.RepoID] = r
		}
		if r.Name != "" {
			repoToCfg["name:"+r.Name] = r
		}
	}
	findRepoCfg := func(repoID, repoName string) (config.RepoConfig, bool) {
		if rc, ok := repoToCfg[repoID]; ok {
			return rc, true
		}
		if rc, ok := repoToCfg["name:"+repoName]; ok {
			return rc, true
		}
		return config.RepoConfig{}, false
	}

	// 1. Seed task cards from watched repos that have a linked Yunxiao issue (so newly linked issues appear immediately)
	for _, rc := range cfg.Repos {
		if !rc.IsEnabled() || rc.LinkedIssueKey == "" {
			continue
		}
		tc := getOrCreate("issue:" + rc.LinkedIssueKey)
		tc.issueKey = rc.LinkedIssueKey
		tc.issueTitle = rc.LinkedIssueSubject
		tc.issueURL = rc.LinkedIssueURL
		tc.issueType = rc.LinkedIssueType
		tc.issueStatus = rc.LinkedIssueStatus
		tc.isLinked = true
		tc.repoID = rc.RepoID
		tc.repoName = rc.Name
		tc.members = appendUniqueMember(tc.members, rc.LinkedIssueAssignee)
	}

	// 1b. Merge ONLY Yunxiao issues matching the active stage code/prefix (never dump unrelated old tickets)
	u.mu.RLock()
	ident := u.identity
	syncing := u.yxBoardSyncing
	stageItems := append([]yunxiao.WorkItem(nil), u.yxStageIssues...)
	u.mu.RUnlock()

	if !u.stageFilterInit {
		u.stageFilterDraft = u.ag.StageFilter()
		u.stageFilterInit = true
	}

	for i := range stageItems {
		it := stageItems[i]
		if it.SerialNumber == "" {
			continue
		}
		tc := getOrCreate("issue:" + it.SerialNumber)
		if tc.issueKey == "" {
			tc.issueKey = it.SerialNumber
		}
		if tc.issueTitle == "" {
			tc.issueTitle = it.Subject
		}
		if tc.issueURL == "" {
			tc.issueURL = it.WebURL
		}
		if tc.issueType == "" {
			tc.issueType = emptyOr(it.WorkitemType.Name, it.CategoryID)
		}
		if tc.issueStatus == "" {
			tc.issueStatus = emptyOr(it.Status.DisplayName, it.Status.Name)
		}
		cp := it
		tc.rawItem = &cp
		tc.members = appendUniqueMember(tc.members, it.AssignedTo.Name)
	}

	// 2. Attach participating peers & recent commits from live Hub peer state
	//    (auto-matches branch names like feat/UVUN-1901-... as well as explicitly linked repos)
	for _, p := range st.Peers {
		for _, pr := range p.Repos {
			issueKey := yunxiao.ExtractIssueKey(pr.Branch)
			if issueKey == "" {
				for _, cm := range pr.RecentCommits {
					if k := yunxiao.ExtractIssueKey(cm.Message); k != "" {
						issueKey = k
						break
					}
				}
			}
			if issueKey == "" {
				if rc, ok := findRepoCfg(pr.RepoID, pr.RepoName); ok && rc.LinkedIssueKey != "" {
					issueKey = rc.LinkedIssueKey
				}
			}
			if issueKey != "" {
				tc := getOrCreate("issue:" + issueKey)
				if tc.repoName == "" {
					tc.repoName = pr.RepoName
				}
				if tc.branch == "" {
					tc.branch = pr.Branch
				}
				tc.members = appendUniqueMember(tc.members, p.DisplayName)
				if len(tc.commits) == 0 && len(pr.RecentCommits) > 0 {
					tc.commits = pr.RecentCommits
				}
			}
		}
	}

	// 3. Group all Bot self-review replies under their Task card
	for _, r := range st.Reviews {
		var key string
		var rc config.RepoConfig
		var hasCfg bool
		rc, hasCfg = findRepoCfg(r.RepoID, r.RepoName)

		if r.LinkedIssue != nil && r.LinkedIssue.SerialNumber != "" {
			key = "issue:" + r.LinkedIssue.SerialNumber
		} else if hasCfg && rc.LinkedIssueKey != "" {
			key = "issue:" + rc.LinkedIssueKey
		} else {
			key = "repo:" + emptyOr(r.RepoID, r.RepoName) + ":" + r.Branch
		}

		tc := getOrCreate(key)
		if tc.repoID == "" {
			tc.repoID = r.RepoID
		}
		if tc.repoName == "" {
			tc.repoName = r.RepoName
		}
		if tc.branch == "" {
			tc.branch = r.Branch
		}
		if r.LinkedIssue != nil {
			if tc.issueKey == "" {
				tc.issueKey = r.LinkedIssue.SerialNumber
			}
			if tc.issueTitle == "" {
				tc.issueTitle = r.LinkedIssue.Subject
			}
			if tc.issueURL == "" {
				tc.issueURL = r.LinkedIssue.WebURL
			}
			if tc.issueType == "" {
				tc.issueType = r.LinkedIssue.Type
			}
			if tc.issueStatus == "" {
				tc.issueStatus = r.LinkedIssue.Status
			}
			tc.members = appendUniqueMember(tc.members, r.LinkedIssue.Assignee)
		}
		tc.members = appendUniqueMember(tc.members, r.DisplayName)
		if len(tc.commits) == 0 && len(r.RecentCommits) > 0 {
			tc.commits = r.RecentCommits
		}

		meta := r.Provider
		if r.Status == protocol.ReviewRunning {
			elapsed := int(time.Since(r.CreatedAt).Seconds())
			if elapsed < 0 {
				elapsed = 0
			}
			meta = fmt.Sprintf("%s · %ds", r.Provider, elapsed)
		} else if r.DurationMs > 0 {
			meta = fmt.Sprintf("%s · %.1fs", r.Provider, float64(r.DurationMs)/1000)
		}
		lbl, col := reviewStyle(th, r.Status)
		summary := r.Summary
		if r.Status == protocol.ReviewRunning && r.Stage != "" {
			summary = r.Stage
		}
		tc.replies = append(tc.replies, botReply{
			botOwner:   r.DisplayName,
			botTag:     "AI 自检",
			badgeText:  lbl,
			badgeColor: col,
			summary:    summary,
			meta:       meta,
			liveLines:  r.LiveLines,
			reportID:   r.ReportID,
			canAutoFix: r.Status == protocol.ReviewIssues || r.Status == protocol.ReviewWarn,
			fixPrompt:  r.FixPrompt,
			isRunning:  r.Status == protocol.ReviewRunning,
			isIssue:    r.Status == protocol.ReviewIssues || r.Status == protocol.ReviewWarn || r.Status == protocol.ReviewNeedsDecision || r.Status == protocol.ReviewError,
			isPass:     r.Status == protocol.ReviewPass,
		})
	}

	// 4. Group cross-peer guard Bot conflict replies under the same Task card
	for _, cp := range conflicts {
		var key string
		if rc, ok := findRepoCfg(cp.RepoID, cp.RepoName); ok && rc.LinkedIssueKey != "" {
			key = "issue:" + rc.LinkedIssueKey
		} else {
			key = "repo:" + emptyOr(cp.RepoID, cp.RepoName) + ":" + cp.SourceBranch
		}
		tc := getOrCreate(key)
		if tc.repoID == "" {
			tc.repoID = cp.RepoID
		}
		if tc.repoName == "" {
			tc.repoName = cp.RepoName
		}
		if tc.branch == "" {
			tc.branch = cp.SourceBranch
		}
		tc.members = appendUniqueMember(tc.members, cp.SourceName)
		tc.members = appendUniqueMember(tc.members, cp.TargetName)

		meta := ""
		if cp.Status == protocol.ConflictRunning {
			elapsed := int(time.Since(cp.CreatedAt).Seconds())
			if elapsed < 0 {
				elapsed = 0
			}
			meta = fmt.Sprintf("%ds", elapsed)
		} else if cp.DurationMs > 0 {
			meta = fmt.Sprintf("%.1fs", float64(cp.DurationMs)/1000)
		}
		lbl, col := conflictStyle(th, cp.Status)
		summary := cp.Summary
		if cp.Status == protocol.ConflictRunning && cp.Stage != "" {
			summary = cp.Stage
		}
		tc.replies = append(tc.replies, botReply{
			botOwner:   cp.TargetName,
			botTag:     "护盘对比",
			badgeText:  lbl,
			badgeColor: col,
			summary:    summary,
			meta:       meta,
			liveLines:  cp.LiveLines,
			fixPrompt:  cp.FixPrompt,
			isRunning:  cp.Status == protocol.ConflictRunning,
			isIssue:    cp.Status == protocol.ConflictText || cp.Status == protocol.ConflictSemantic || cp.Status == protocol.ConflictBoth,
			isPass:     cp.Status == protocol.ConflictClean,
		})
	}

	// 4b. Attach live Feishu thread messages to their matching task cards
	for _, tm := range st.ThreadMessages {
		if tm.IssueKey == "" {
			continue
		}
		if tc, ok := taskMap["issue:"+tm.IssueKey]; ok {
			tc.threadMessages = append(tc.threadMessages, tm)
		}
	}

	// 5. Strict global project/stage code filter + deduplicate self-alias avatars + mark superseded replies,
	//    then partition task cards into 3 Kanban columns using ONLY each Bot's latest verdict.
	activeStage := strings.TrimSpace(u.ag.StageFilter())
	stageLower := strings.ToLower(activeStage)

	var todoCards, doingCards, doneCards []*taskCard
	for _, key := range taskOrder {
		tc := taskMap[key]

		// Strictly isolate Kanban cards to the global project/stage code so unrelated tasks never mix in,
		// EXCEPT always surface cards that currently have an actively running self-review / auto-fix.
		if stageLower != "" {
			hasActiveRun := false
			for _, rep := range tc.replies {
				if rep.isRunning {
					hasActiveRun = true
					break
				}
			}
			matched := hasActiveRun ||
				strings.Contains(strings.ToLower(tc.issueTitle), stageLower) ||
				strings.Contains(strings.ToLower(tc.issueKey), stageLower) ||
				strings.Contains(strings.ToLower(tc.branch), stageLower)
			if !matched {
				continue
			}
		}

		// Collapse current user's Yunxiao name + Git/DisplayName alias into one avatar
		if ident.YunxiaoName != "" && len(tc.members) > 1 {
			hasYX := false
			for _, m := range tc.members {
				if m == ident.YunxiaoName {
					hasYX = true
					break
				}
			}
			if hasYX {
				var dedup []string
				for _, m := range tc.members {
					if m != ident.YunxiaoName && (m == ident.GitName || m == cfg.DisplayName) {
						continue
					}
					dedup = append(dedup, m)
				}
				tc.members = dedup
			}
		}

		seenBot := make(map[string]bool)
		hasRunning, hasIssue, hasPass := false, false, false
		for i := range tc.replies {
			botKey := tc.replies[i].botOwner + "|" + tc.replies[i].botTag
			if seenBot[botKey] {
				tc.replies[i].superseded = true
				continue
			}
			seenBot[botKey] = true
			if tc.replies[i].isRunning {
				hasRunning = true
			}
			if tc.replies[i].isIssue {
				hasIssue = true
			}
			if tc.replies[i].isPass {
				hasPass = true
			}
		}
		stLower := strings.ToLower(tc.issueStatus)
		isYXDone := strings.Contains(tc.issueStatus, "完成") || strings.Contains(tc.issueStatus, "解决") || strings.Contains(tc.issueStatus, "关闭") || strings.Contains(stLower, "done")
		isYXDoing := strings.Contains(tc.issueStatus, "处理中") || strings.Contains(tc.issueStatus, "进行中") || strings.Contains(tc.issueStatus, "开发中") || strings.Contains(stLower, "progress")
		isYXBlocked := isBlockedStatus(tc.issueStatus)

		switch {
		case hasRunning:
			doingCards = append(doingCards, tc)
		case isYXBlocked:
			todoCards = append(todoCards, tc)
		case isYXDone:
			doneCards = append(doneCards, tc)
		case isYXDoing:
			doingCards = append(doingCards, tc)
		case hasIssue:
			todoCards = append(todoCards, tc)
		case hasPass:
			doneCards = append(doneCards, tc)
		default:
			todoCards = append(todoCards, tc)
		}
	}

	// Sort 执行中 cards by urgency so conflicts & actively running bots are ALWAYS at the top (above idle tasks)
	cardScore := func(tc *taskCard) int {
		score := 0
		for _, rp := range tc.replies {
			if rp.superseded {
				continue
			}
			if rp.isIssue {
				score += 100
			}
			if rp.isRunning {
				score += 50
			}
		}
		if len(tc.threadMessages) > 0 {
			score += 10
		}
		return score
	}
	sort.SliceStable(doingCards, func(i, j int) bool {
		return cardScore(doingCards[i]) > cardScore(doingCards[j])
	})

	// Compact Global Project-Code Badge + Identity Bar above the 3 Kanban columns
	idParts := []string{}
	if ident.YunxiaoName != "" {
		idParts = append(idParts, ident.YunxiaoName)
	}
	if ident.GitName != "" && ident.GitName != ident.YunxiaoName {
		idParts = append(idParts, "Git:"+ident.GitName)
	}
	idLabel := emptyOr(strings.Join(idParts, " · "), cfg.DisplayName)
	totalShown := len(todoCards) + len(doingCards) + len(doneCards)

	ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Children(func() {
		ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "项目编号:").FontSize(11).TextColor(th.TextMuted)
			u.pill(c, activeStage, ui.Hex("#AF52DE"), th.Dark)
			ui.Text(c, fmt.Sprintf("(%d 项)", totalShown)).FontSize(10.5).TextColor(th.TextMuted)
			if u.ag.YunxiaoAvailable() {
				syncTxt := "同步"
				if syncing {
					syncTxt = "同步中..."
				}
				if ui.Button(c, syncTxt).Clicked() && !syncing {
					go u.syncIdentityAndIssues()
					u.showToast("正在按全局编号「" + activeStage + "」同步任务...")
				}
			}
			if ui.Button(c, "更改编号").Clicked() {
				u.activeTab = 4
			}
		})
		ui.Text(c, "👤 "+idLabel).FontSize(10.5).TextColor(th.TextMuted)
	})

	// Sort blocked cards to the top of 待处理 so blockers stand out immediately
	var blockedFirst, normalTodo []*taskCard
	for _, tc := range todoCards {
		if isBlockedStatus(tc.issueStatus) {
			blockedFirst = append(blockedFirst, tc)
		} else {
			normalTodo = append(normalTodo, tc)
		}
	}
	todoCards = append(blockedFirst, normalTodo...)

	// 3-Column Trello-style Kanban Board (each column fills height & scrolls independently)
	colBg := ui.RGBA(255, 255, 255, 0.03)
	if !th.Dark {
		colBg = ui.RGBA(0, 0, 0, 0.035)
	}
	ui.Row(c).Grow(1).FillWidth().Gap(10).Children(func() {
		u.renderKanbanColumn(c, th, "待处理", th.Danger, todoCards, colBg, cardBg, cardBorder, subtleBg, "风平浪静，暂无待处理任务")
		u.renderKanbanColumn(c, th, "执行中", th.Accent, doingCards, colBg, cardBg, cardBorder, subtleBg, "空闲待命中")
		u.renderKanbanColumn(c, th, "已通过", th.Success, doneCards, colBg, cardBg, cardBorder, subtleBg, "全部通过的任务会归档于此")
	})
}

func (u *appUI) renderKanbanColumn(c *ui.Context, th *ui.Theme, title string, dotColor ui.Color, cards []*taskCard, colBg, cardBg, cardBorder, subtleBg ui.Color, emptyText string) {
	ui.Column(c).Grow(1).FillHeight().Padding(8).Radius(10).Background(colBg).Border(1, cardBorder).Gap(8).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Padding(0, 2).Children(func() {
			ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
				ui.Box(c).Size(7, 7).Radius(4).Background(dotColor)
				ui.Text(c, title).FontSize(12).Bold().TextColor(th.Text)
			})
			ui.Text(c, fmt.Sprintf("%d", len(cards))).FontSize(11).TextColor(th.TextMuted)
		})

		if len(cards) == 0 {
			ui.Box(c).FillWidth().Padding(14, 8).Radius(8).Center().Children(func() {
				ui.Text(c, emptyText).FontSize(10.5).TextColor(th.TextMuted)
			})
			return
		}

		maxCards := 12
		if len(cards) < maxCards {
			maxCards = len(cards)
		}
		ui.Scroll(c).Grow(1).FillWidth().Children(func() {
			ui.Column(c).FillWidth().Padding(0, 8, 0, 0).Gap(8).Children(func() {
				for _, tc := range cards[:maxCards] {
			card := tc
			blocked := isBlockedStatus(card.issueStatus)
			thisBorder := cardBorder
			thisBg := cardBg
			if blocked {
				thisBorder = th.Danger
				thisBorder.A = 165
				thisBg = th.Danger
				thisBg.A = 18
			}
			ui.Column(c).FillWidth().Padding(9, 10).Radius(9).Background(thisBg).Border(1, thisBorder).Gap(7).Children(func() {
				// ── 1. 任务头 (Row1: 编号+状态; Row2: 操作按钮，绝不被滚动条遮挡) ──
				ui.Column(c).FillWidth().Gap(5).Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(4).Children(func() {
						ui.Row(c).Gap(5).AlignItems(ui.Center).Children(func() {
							if card.issueKey != "" {
								iURL := card.issueURL
								iKey := card.issueKey
								box := ui.Box(c).Padding(2, 7).Radius(5).Background(ui.RGBA(175, 82, 222, 0.22)).Children(func() {
									ui.Text(c, iKey).FontSize(10).Bold().TextColor(ui.Hex("#AF52DE"))
								})
								if box.Clicked() && iURL != "" {
									_ = mygo.Shell.OpenExternal(iURL)
								}
							}
							if blocked {
								u.pill(c, "🚧 已阻塞", th.Danger, th.Dark)
							} else if card.issueStatus != "" {
								stColor := th.TextMuted
								if strings.Contains(card.issueStatus, "处理中") || strings.Contains(card.issueStatus, "进行中") {
									stColor = th.Accent
								} else if strings.Contains(card.issueStatus, "完成") || strings.Contains(card.issueStatus, "解决") {
									stColor = th.Success
								}
								u.pill(c, card.issueStatus, stColor, th.Dark)
							}
						})
						if card.isLinked && card.issueKey != "" {
							iKey := card.issueKey
							if ui.Button(c, "×").Clicked() {
								if err := u.ag.UnlinkIssueFromRepo(iKey); err != nil {
									u.showToast(err.Error())
								} else {
									u.showToast("已取消关联 " + iKey)
								}
							}
						}
					})

					if card.issueKey != "" {
						iKey := card.issueKey
						ui.Row(c).FillWidth().Gap(5).AlignItems(ui.Center).Children(func() {
							if u.ag.IssueThreadID(iKey) != "" {
								u.pill(c, "💬 话题中", th.Success, th.Dark)
							} else {
								subj := card.issueTitle
								iURL := card.issueURL
								assignee := ""
								if len(card.members) > 0 {
									assignee = card.members[0]
								}
								if ui.Button(c, "新建话题").Clicked() {
									go func() {
										if _, err := u.ag.CreateTaskTopic(u.ctx, iKey, subj, iURL, assignee); err != nil {
											u.showToast("新建话题失败: " + err.Error())
										} else {
											u.showToast("已在飞书群新建 " + iKey + " 任务话题")
										}
									}()
								}
							}
							prompt := buildAgentTaskPrompt(card)
							if ui.Button(c, "复制给Agent").Clicked() {
								mygo.Clipboard.WriteText(prompt)
								u.showToast("已复制 " + iKey + " 开发指令，可直接发给 Agent")
							}
						})
					}

					taskTitle := card.issueTitle
					if taskTitle == "" {
						taskTitle = emptyOr(card.repoName, "未命名任务")
					}
					ui.Text(c, truncateHead(taskTitle, 44)).FontSize(12).Bold().TextColor(th.Text)
					if card.repoName != "" {
						sub := card.repoName
						if card.branch != "" {
							sub += " @ " + card.branch
						}
						ui.Text(c, truncateHead(sub, 34)).FontSize(9.5).TextColor(th.TextMuted)
					}
				})

				// ── 2. 参与人 (负责人 + 参与队友头像) ──
				if len(card.members) > 0 {
					ui.Row(c).FillWidth().Gap(4).AlignItems(ui.Center).Children(func() {
						ui.Text(c, "参与:").FontSize(9.5).TextColor(th.TextMuted)
						maxM := 5
						if len(card.members) < maxM {
							maxM = len(card.members)
						}
						for _, m := range card.members[:maxM] {
							ui.Box(c).Size(18, 18).Radius(9).Background(peerAvatarColor(m)).Center().Children(func() {
								ui.Text(c, peerInitial(m)).FontSize(8.5).Bold().TextColor(ui.Hex("#FFFFFF"))
							})
						}
						if len(card.members) > maxM {
							ui.Text(c, fmt.Sprintf("+%d", len(card.members)-maxM)).FontSize(9).TextColor(th.TextMuted)
						}
					})
				}

				// ── 3. 不同 Bot 的回复记录 (冲突/审查/自动修复置顶显示，默认只展示每个 Bot 最新结论) ──
				expanded := u.expandedTasks != nil && u.expandedTasks[card.key]
				if len(card.replies) > 0 {
					var visibleReplies []botReply
					histCount := 0
					for _, rp := range card.replies {
						if rp.superseded {
							histCount++
							if expanded {
								visibleReplies = append(visibleReplies, rp)
							}
						} else {
							visibleReplies = append(visibleReplies, rp)
						}
					}
					ui.Column(c).FillWidth().Gap(4).Children(func() {
						ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
							ui.Text(c, fmt.Sprintf("Bot 状态 (%d)", len(card.replies))).FontSize(9.5).Bold().TextColor(th.TextMuted)
							if histCount > 0 || len(card.commits) > 0 {
								togTxt := fmt.Sprintf("展开历史 (+%d)", histCount)
								if histCount == 0 {
									togTxt = fmt.Sprintf("提交 (%d)", len(card.commits))
								}
								if expanded {
									togTxt = "收起"
								}
								ck := card.key
								if ui.Button(c, togTxt).Clicked() {
									if u.expandedTasks == nil {
										u.expandedTasks = make(map[string]bool)
									}
									u.expandedTasks[ck] = !u.expandedTasks[ck]
								}
							}
						})
						for _, rp := range visibleReplies {
							reply := rp
							ui.Column(c).FillWidth().Padding(6, 7).Radius(6).Background(subtleBg).Border(1, cardBorder).Gap(3).Children(func() {
								ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(4).Children(func() {
									ui.Row(c).Gap(4).AlignItems(ui.Center).Children(func() {
										ui.Box(c).Size(15, 15).Radius(8).Background(peerAvatarColor(reply.botOwner)).Center().Children(func() {
											ui.Text(c, peerInitial(reply.botOwner)).FontSize(8).Bold().TextColor(ui.Hex("#FFFFFF"))
										})
										ui.Text(c, truncateHead(reply.botOwner, 8)+" Bot").FontSize(10).Bold().TextColor(th.Text)
									})
									badgeTxt := reply.badgeText
									badgeCol := reply.badgeColor
									if reply.superseded {
										badgeTxt = "历史·" + badgeTxt
										badgeCol = th.TextMuted
									}
									u.pill(c, badgeTxt, badgeCol, th.Dark)
								})
								if reply.meta != "" {
									ui.Text(c, reply.botTag+" · "+reply.meta).FontSize(9).TextColor(th.TextMuted)
								}
								ui.Text(c, truncateHead(reply.summary, 44)).FontSize(10).TextColor(th.Text)

								if len(reply.liveLines) > 0 && reply.isRunning {
									last := reply.liveLines[len(reply.liveLines)-1]
									termBg := ui.RGBA(0, 0, 0, 0.26)
									if !th.Dark {
										termBg = ui.RGBA(0, 0, 0, 0.06)
									}
									ui.Box(c).FillWidth().Padding(3, 5).Radius(4).Background(termBg).Children(func() {
										ui.Text(c, "> "+truncateHead(last, 28)).FontSize(9).TextColor(th.TextMuted)
									})
								}

								if !reply.superseded && !reply.isPass && ((reply.canAutoFix && reply.reportID != "") || reply.fixPrompt != "") {
									ui.Row(c).FillWidth().Gap(4).AlignItems(ui.Center).Children(func() {
										if reply.canAutoFix && reply.reportID != "" {
											rid := reply.reportID
											if ui.PrimaryButton(c, "自动修复").Clicked() {
												if err := u.ag.TriggerAutoFix(u.ctx, rid); err != nil {
													u.showToast("无法启动修复: " + err.Error())
												} else {
													u.showToast("已启动本地 AI 自动修复循环")
												}
											}
										}
										if reply.fixPrompt != "" {
											pText := reply.fixPrompt
											if ui.Button(c, "复制").Clicked() {
												mygo.Clipboard.WriteText(pText)
												u.showToast("已复制修复指令")
											}
										}
									})
								}
							})
						}
					})
				} else if blocked {
					note := u.ag.IssueNote(card.issueKey)
					if note == "" {
						note = "任务已阻塞，等待前置依赖或团队在飞书群确认"
					}
					blkBg := th.Danger
					blkBg.A = 28
					ui.Box(c).FillWidth().Padding(5, 7).Radius(6).Background(blkBg).Children(func() {
						ui.Text(c, "🚧 "+truncateHead(note, 56)).FontSize(9.5).TextColor(th.Text)
					})
				} else {
					ui.Text(c, "等待首次提交或点击「重检」生成 Bot 回复").FontSize(9.5).TextColor(th.TextMuted)
				}

				// ── 4. 最近提交记录（有 Bot 状态时默认折叠，点「提交 (N)」展开查看） ──
				if len(card.commits) > 0 && (len(card.replies) == 0 || expanded) {
					ui.Column(c).FillWidth().Padding(5, 7).Radius(6).Background(subtleBg).Gap(3).Children(func() {
						ui.Text(c, fmt.Sprintf("最近提交 (%d)", len(card.commits))).FontSize(9.5).Bold().TextColor(th.TextMuted)
						maxC := 2
						if expanded {
							maxC = 5
						}
						if len(card.commits) < maxC {
							maxC = len(card.commits)
						}
						for _, cm := range card.commits[:maxC] {
							commit := cm
							ui.Column(c).FillWidth().Gap(1).Children(func() {
								ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
									ui.Text(c, fmt.Sprintf("• %s %s", commit.ShortSHA, truncateHead(commit.Author, 8))).FontSize(9.5).Bold().TextColor(th.Text)
									if commit.Timestamp != "" {
										ui.Text(c, commit.Timestamp).FontSize(8.5).TextColor(th.TextMuted)
									}
								})
								ui.Text(c, "  "+truncateHead(commit.Message, 26)).FontSize(9.5).TextColor(th.TextMuted)
							})
						}
					})
				}
				// ── 5. 飞书话题实时跟进（含一键发给 Agent / 自动修复） ──
				if len(card.threadMessages) > 0 {
					ui.Column(c).FillWidth().Padding(5, 7).Radius(6).Background(subtleBg).Gap(4).Children(func() {
						ui.Text(c, fmt.Sprintf("💬 飞书新反馈 (%d)", len(card.threadMessages))).FontSize(9.5).Bold().TextColor(th.Accent)
						ui.Row(c).FillWidth().Gap(4).Children(func() {
							iKey := card.issueKey
							iTitle := card.issueTitle
							iBranch := card.branch
							tMsgs := card.threadMessages
							if ui.Button(c, "发给Agent").Grow(1).Clicked() {
								prompt := u.ag.BuildFeishuAgentPrompt(iKey, iTitle, iBranch, tMsgs)
								mygo.Clipboard.WriteText(prompt)
								u.showToast("已复制飞书反馈上下文，可直接粘贴给 Agent")
							}
							if ui.Button(c, "自动修复").Grow(1).Clicked() {
								go func() {
									if err := u.ag.TriggerFeishuAutoFix(u.ctx, iKey, "", ""); err != nil {
										u.showToast("启动自动修复失败: " + err.Error())
									} else {
										u.showToast("已按飞书反馈启动 Agent 自动排查修复")
									}
								}()
							}
						})
						maxT := 2
						if expanded {
							maxT = 6
						}
						if len(card.threadMessages) < maxT {
							maxT = len(card.threadMessages)
						}
						for _, tm := range card.threadMessages[:maxT] {
							who := tm.SenderName
							if who == "" {
								who = "群成员"
							}
							prefix := "• " + who + ": "
							if len(tm.Mentions) > 0 {
								prefix = "🔔 " + who + ": "
							}
							ui.Text(c, prefix+truncateHead(tm.Text, 38)).FontSize(9.5).TextColor(th.Text)
						}
					})
				}
			})
		}
			})
		})
	})
}

func (u *appUI) renderProjectsTab(c *ui.Context, th *ui.Theme, st protocol.HubState, cfg config.Config, cardBg, cardBorder, subtleBg ui.Color) {
	ui.Column(c).FillWidth().Gap(8).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
			ui.Text(c, fmt.Sprintf("监听项目 (%d/%d)", countEnabledRepos(cfg.Repos), len(cfg.Repos))).
				FontSize(12).Bold().TextColor(th.TextMuted)
			ui.Row(c).Gap(6).Children(func() {
				if u.ag.YunxiaoAvailable() {
					yxLabel := "从云效选择"
					if u.yxPickerOpen {
						yxLabel = "收起云效"
					}
					if ui.Button(c, yxLabel).Clicked() {
						u.yxPickerOpen = !u.yxPickerOpen
						if u.yxPickerOpen && len(u.yxRepos) == 0 && !u.yxLoading {
							go u.loadYunxiaoRepos(u.yxSearch)
						}
					}
				}
				if ui.Button(c, "+ 本地项目").Clicked() {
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
						if rc, err := u.ag.AddRepo(u.ctx, paths[0], true); err != nil {
							u.showToast("添加失败: " + err.Error())
						} else {
							u.showToast("已添加项目 " + rc.Name)
						}
					}()
				}
			})
		})

		if u.yxPickerOpen {
			u.renderYunxiaoPicker(c, th, cfg, cardBg, cardBorder, subtleBg)
		}

		if len(cfg.Repos) == 0 {
			ui.Column(c).FillWidth().Padding(18).Radius(10).Background(subtleBg).Border(1, cardBorder).
				AlignItems(ui.Center).Gap(6).Children(func() {
				ui.Text(c, "尚未添加要监听的 Git 项目").FontSize(12.5).TextColor(th.Text)
				ui.Text(c, "点右上角「从云效选择」或「+ 本地项目」加入需要监听的项目").FontSize(11).TextColor(th.TextMuted)
			})
		} else {
			ui.Column(c).FillWidth().Gap(8).Children(func() {
				for _, r := range cfg.Repos {
					rc := r
					on := rc.IsEnabled()
					latestRev := latestReviewForRepo(st.Reviews, rc.RepoID, rc.Name)
					repoPeers := peersOnRepo(st.Peers, rc.RepoID, rc.Name)

					ui.Column(c).FillWidth().Padding(10, 12).Radius(10).Background(cardBg).Border(1, cardBorder).Gap(6).Children(func() {
						ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Children(func() {
							ui.Row(c).Gap(7).AlignItems(ui.Center).Grow(1).Children(func() {
								ui.Text(c, "项目: "+emptyOr(rc.Name, rc.Path)).FontSize(13).Bold().TextColor(th.Text)
								if latestRev != nil {
									lbl, col := reviewStyle(th, latestRev.Status)
									u.pill(c, lbl, col, th.Dark)
								}
							})
							ui.Row(c).Gap(5).AlignItems(ui.Center).Children(func() {
								if ui.Button(c, "扫描").Clicked() {
									go u.ag.ScanAndPublishRepo(u.ctx, rc, true)
									u.showToast("正在扫描 " + rc.Name)
								}
								if webURL := rc.WebURL(); webURL != "" {
									if ui.Button(c, "打开云效").Clicked() {
										_ = mygo.Shell.OpenExternal(webURL)
									}
								}
								if rc.YunxiaoRepoID > 0 {
									brLabel := "分支"
									if u.yxBranchRepo == rc.YunxiaoRepoID {
										brLabel = "收起"
									}
									if ui.Button(c, brLabel).Clicked() {
										if u.yxBranchRepo == rc.YunxiaoRepoID {
											u.yxBranchRepo = 0
											u.yxBranches = nil
										} else {
											u.yxBranchRepo = rc.YunxiaoRepoID
											go u.loadYunxiaoBranches(rc.YunxiaoRepoID)
										}
									}
								}
								if ui.Button(c, "移除").Clicked() {
									go u.ag.RemoveRepo(rc.Path)
									u.showToast("已移除 " + rc.Name)
								}
								if ui.Switch(c, &on).Clicked() {
									u.ag.ToggleRepoEnabled(rc.Path)
								}
							})
						})

						if len(repoPeers) > 0 {
							ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
								ui.Text(c, "协作成员:").FontSize(11).TextColor(th.TextMuted)
								u.renderAvatarStrip(c, th, repoPeers, cfg.PeerID, 5, false)
								if len(repoPeers[0].Repos) > 0 {
									ui.Text(c, "· "+repoPeers[0].Repos[0].Branch).FontSize(10.5).TextColor(th.TextMuted)
								}
							})
						}

						if latestRev != nil {
							summary := latestRev.Summary
							if latestRev.Status == protocol.ReviewRunning && latestRev.Stage != "" {
								summary = latestRev.Stage
							}
							ui.Text(c, truncateHead(summary, 78)).FontSize(11.5).TextColor(th.TextMuted)
						} else {
							ui.Text(c, truncatePath(rc.Path, 70)).FontSize(10.5).TextColor(th.TextMuted)
						}

						if rc.LinkedIssueKey != "" {
							iURL := rc.LinkedIssueURL
							ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
								box := ui.Box(c).Padding(1, 6).Radius(5).Background(ui.RGBA(175, 82, 222, 0.22)).Children(func() {
									ui.Text(c, rc.LinkedIssueKey).FontSize(10).Bold().TextColor(ui.Hex("#AF52DE"))
								})
								if box.Clicked() && iURL != "" {
									_ = mygo.Shell.OpenExternal(iURL)
								}
								ui.Text(c, truncateHead(rc.LinkedIssueSubject, 56)).FontSize(10.5).TextColor(th.TextMuted)
							})
						}

						if rc.YunxiaoRepoID > 0 && u.yxBranchRepo == rc.YunxiaoRepoID {
							u.renderYunxiaoBranchTree(c, th, rc.YunxiaoRepoID, subtleBg, cardBorder)
						}
					})
				}
			})
		}
	})
}

func (u *appUI) loadYunxiaoRepos(search string) {
	u.mu.Lock()
	u.yxLoading = true
	u.yxErr = ""
	fly := u.flyout
	u.mu.Unlock()
	if fly != nil {
		fly.Invalidate()
	}

	repos, err := u.ag.ListYunxiaoRepos(u.ctx, search)
	u.mu.Lock()
	u.yxLoading = false
	if err != nil {
		u.yxErr = err.Error()
	} else {
		u.yxRepos = repos
	}
	f := u.flyout
	u.mu.Unlock()
	if f != nil {
		f.Invalidate()
	}
}

func (u *appUI) loadYunxiaoBranches(repoID int64) {
	u.mu.Lock()
	u.yxBranchLoad = true
	u.yxSelBranch = ""
	u.yxCommits = nil
	if u.yxCollapsedGrp == nil {
		u.yxCollapsedGrp = make(map[string]bool)
	}
	fly := u.flyout
	u.mu.Unlock()
	if fly != nil {
		fly.Invalidate()
	}

	branches, err := u.ag.ListYunxiaoBranches(u.ctx, repoID)
	u.mu.Lock()
	u.yxBranchLoad = false
	if err == nil {
		u.yxBranches = branches
	}
	f := u.flyout
	u.mu.Unlock()
	if f != nil {
		f.Invalidate()
	}
	if err != nil {
		u.showToast("拉取云效分支失败")
	}
}

func (u *appUI) loadYunxiaoCommits(repoID int64, branch string) {
	u.mu.Lock()
	u.yxSelBranch = branch
	u.yxCommitsLoad = true
	u.yxCommits = nil
	fly := u.flyout
	u.mu.Unlock()
	if fly != nil {
		fly.Invalidate()
	}

	commits, err := u.ag.ListYunxiaoCommits(u.ctx, repoID, branch, 7)
	u.mu.Lock()
	// Guard against stale response if user switched branches quickly
	if u.yxSelBranch == branch {
		u.yxCommitsLoad = false
		if err == nil {
			u.yxCommits = commits
		}
	}
	f := u.flyout
	u.mu.Unlock()
	if f != nil {
		f.Invalidate()
	}
	if err != nil {
		u.showToast("拉取提交记录失败")
	}
}

type branchGroup struct {
	prefix   string // "" for root branches (master/main/release)
	branches []yunxiao.Branch
}

func groupBranchesTree(branches []yunxiao.Branch) []branchGroup {
	order := []string{}
	byPrefix := map[string][]yunxiao.Branch{}
	for _, b := range branches {
		prefix := ""
		if idx := strings.Index(b.Name, "/"); idx > 0 {
			prefix = b.Name[:idx]
		}
		if _, exists := byPrefix[prefix]; !exists {
			order = append(order, prefix)
		}
		byPrefix[prefix] = append(byPrefix[prefix], b)
	}
	// Always place root branches ("") first
	var res []branchGroup
	if roots, ok := byPrefix[""]; ok {
		res = append(res, branchGroup{prefix: "", branches: roots})
	}
	for _, p := range order {
		if p == "" {
			continue
		}
		res = append(res, branchGroup{prefix: p, branches: byPrefix[p]})
	}
	return res
}

func (u *appUI) renderYunxiaoBranchTree(c *ui.Context, th *ui.Theme, repoID int64, subtleBg, cardBorder ui.Color) {
	u.mu.RLock()
	bLoad := u.yxBranchLoad
	branches := append([]yunxiao.Branch(nil), u.yxBranches...)
	selBranch := u.yxSelBranch
	cLoad := u.yxCommitsLoad
	commits := append([]yunxiao.CommitInfo(nil), u.yxCommits...)
	collapsed := map[string]bool{}
	for k, v := range u.yxCollapsedGrp {
		collapsed[k] = v
	}
	u.mu.RUnlock()

	ui.Column(c).FillWidth().Padding(8, 10).Radius(8).Background(subtleBg).Border(1, cardBorder).Gap(5).Children(func() {
		if bLoad {
			ui.Text(c, "正在通过 aliyun CLI 拉取云效分支树...").FontSize(11).TextColor(th.Accent)
			return
		}
		if len(branches) == 0 {
			ui.Text(c, "暂无远端分支记录").FontSize(11).TextColor(th.TextMuted)
			return
		}

		groups := groupBranchesTree(branches)
		for _, grp := range groups {
			g := grp
			if g.prefix == "" {
				// Root branches rendered directly at top level
				for _, br := range g.branches {
					u.renderBranchNode(c, th, repoID, br, br.Name, false, selBranch, cLoad, commits, cardBorder)
				}
				continue
			}

			isCollapsed := collapsed[g.prefix]
			arrow := "▾"
			if isCollapsed {
				arrow = "▸"
			}
			if ui.Row(c).FillWidth().Padding(3, 4).Radius(5).AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
				ui.Text(c, fmt.Sprintf("%s  %s/", arrow, g.prefix)).FontSize(11.5).Bold().TextColor(th.Accent)
				ui.Text(c, fmt.Sprintf("%d", len(g.branches))).FontSize(10.5).TextColor(th.TextMuted)
			}).Clicked() {
				u.mu.Lock()
				if u.yxCollapsedGrp == nil {
					u.yxCollapsedGrp = make(map[string]bool)
				}
				u.yxCollapsedGrp[g.prefix] = !isCollapsed
				u.mu.Unlock()
			}

			if !isCollapsed {
				ui.Column(c).FillWidth().Padding(0, 0, 2, 12).Gap(3).Children(func() {
					for i, br := range g.branches {
						shortName := strings.TrimPrefix(br.Name, g.prefix+"/")
						isLast := i == len(g.branches)-1
						u.renderBranchNode(c, th, repoID, br, shortName, !isLast, selBranch, cLoad, commits, cardBorder)
					}
				})
			}
		}
	})
}

func (u *appUI) renderBranchNode(c *ui.Context, th *ui.Theme, repoID int64, br yunxiao.Branch, label string, hasNext bool, selBranch string, cLoad bool, commits []yunxiao.CommitInfo, cardBorder ui.Color) {
	isSelected := selBranch == br.Name
	branchIcon := "▸"
	if isSelected {
		branchIcon = "▾"
	}
	treePrefix := ""
	if label != br.Name {
		if hasNext {
			treePrefix = "├─ "
		} else {
			treePrefix = "└─ "
		}
	}

	rowBg := ui.Transparent
	if isSelected {
		rowBg = th.Accent
		rowBg.A = 28
	}

	if ui.Column(c).FillWidth().Padding(4, 6).Radius(6).Background(rowBg).Gap(1).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(6).Children(func() {
			ui.Text(c, fmt.Sprintf("%s%s %s", treePrefix, branchIcon, label)).FontSize(11.5).Bold().TextColor(th.Text)
			ui.Text(c, fmt.Sprintf("%s · %s", br.Commit.ShortID, br.Commit.AuthorName)).FontSize(10).TextColor(th.TextMuted)
		})
		if !isSelected && br.Commit.Title != "" {
			ui.Text(c, "    "+truncateHead(br.Commit.Title, 74)).FontSize(10).TextColor(th.TextMuted)
		}
	}).Clicked() {
		if isSelected {
			u.mu.Lock()
			u.yxSelBranch = ""
			u.yxCommits = nil
			u.mu.Unlock()
		} else {
			go u.loadYunxiaoCommits(repoID, br.Name)
		}
	}

	// Expanded: show latest 7 commits of this branch
	if isSelected {
		commitBg := ui.RGBA(0, 0, 0, 0.16)
		if !th.Dark {
			commitBg = ui.RGBA(0, 0, 0, 0.04)
		}
		ui.Column(c).FillWidth().Padding(6, 8).Radius(6).Background(commitBg).Border(1, cardBorder).Gap(4).Children(func() {
			ui.Text(c, fmt.Sprintf("最近 7 条提交 · %s", br.Name)).FontSize(10.5).Bold().TextColor(th.Accent)
			if cLoad {
				ui.Text(c, "正在拉取最近 7 条提交记录...").FontSize(10.5).TextColor(th.TextMuted)
				return
			}
			if len(commits) == 0 {
				ui.Text(c, "暂无提交记录").FontSize(10.5).TextColor(th.TextMuted)
				return
			}
			for _, cm := range commits {
				commit := cm
				shortTime := formatShortDate(commit.CommittedDate)
				if ui.Column(c).FillWidth().Padding(2, 4).Radius(4).Gap(1).Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
						ui.Text(c, fmt.Sprintf("• %s  %s", commit.ShortID, commit.AuthorName)).FontSize(10.5).Bold().TextColor(th.Text)
						ui.Text(c, shortTime).FontSize(9.5).TextColor(th.TextMuted)
					})
					ui.Text(c, "  "+truncateHead(commit.Title, 76)).FontSize(10.5).TextColor(th.TextMuted)
				}).Clicked() {
					mygo.Clipboard.WriteText(commit.ShortID)
					u.showToast("已复制 Commit " + commit.ShortID)
				}
			}
		})
	}
}

func truncateHead(s string, maxRunes int) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "…"
}

func formatShortDate(raw string) string {
	if raw == "" {
		return ""
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.Local().Format("01-02 15:04")
	}
	if len(raw) >= 16 {
		return raw[5:16]
	}
	return raw
}

func (u *appUI) renderYunxiaoPicker(c *ui.Context, th *ui.Theme, cfg config.Config, cardBg, cardBorder, subtleBg ui.Color) {
	u.mu.RLock()
	loading := u.yxLoading
	yxErr := u.yxErr
	repos := append([]yunxiao.Repository(nil), u.yxRepos...)
	u.mu.RUnlock()

	watchedSet := make(map[string]bool, len(cfg.Repos))
	for _, r := range cfg.Repos {
		watchedSet[r.Path] = true
	}

	ui.Column(c).FillWidth().Padding(10, 12).Radius(10).Background(cardBg).Border(1, cardBorder).Gap(8).Children(func() {
		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
			inp := ui.TextInput(c, &u.yxSearch).Placeholder("搜索云效仓库（如 zservice / jongflow）").Grow(1)
			if inp.Submitted() {
				go u.loadYunxiaoRepos(u.yxSearch)
			}
			if ui.Button(c, "搜索").Clicked() {
				go u.loadYunxiaoRepos(u.yxSearch)
			}
		})
		if loading {
			ui.Text(c, "正在通过 aliyun CLI 查询云效代码库...").FontSize(11).TextColor(th.Accent)
			return
		}
		if yxErr != "" {
			ui.Text(c, yxErr).FontSize(11).TextColor(th.Danger)
			return
		}
		if len(repos) == 0 {
			ui.Text(c, "未查到匹配的云效仓库").FontSize(11).TextColor(th.TextMuted)
			return
		}
		maxShow := 15
		if len(repos) < maxShow {
			maxShow = len(repos)
		}
		for _, item := range repos[:maxShow] {
			repo := item
			ui.Row(c).FillWidth().Padding(6, 8).Radius(8).Background(subtleBg).AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Children(func() {
				ui.Column(c).Gap(1).Grow(1).Children(func() {
					ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
						ui.Text(c, repo.Name).FontSize(12).Bold().TextColor(th.Text)
						if repo.LocalPath != "" {
							u.pill(c, "本机已有", th.Success, th.Dark)
						}
					})
					sub := repo.PathWithNamespace
					if repo.LocalPath != "" {
						sub = truncatePath(repo.LocalPath, 64)
					}
					ui.Text(c, sub).FontSize(10).TextColor(th.TextMuted)
				})
				if repo.LocalPath != "" {
					if watchedSet[repo.LocalPath] {
						u.pill(c, "已监听", th.Accent, th.Dark)
					} else if ui.PrimaryButton(c, "监听").Clicked() {
						go func() {
							if _, err := u.ag.AddYunxiaoRepo(u.ctx, repo); err != nil {
								u.showToast("添加失败: " + err.Error())
							} else {
								u.showToast("已加入云效项目 " + repo.Name)
							}
						}()
					}
				} else {
					ui.Row(c).Gap(4).Children(func() {
						if ui.Button(c, "关联目录").Clicked() {
							go func() {
								paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
									Title:       "选择 " + repo.Name + " 的本机目录",
									Directory:   true,
									Multiple:    false,
									ButtonLabel: "关联并监听",
								})
								if err != nil || len(paths) == 0 {
									return
								}
								linked := repo
								linked.LocalPath = paths[0]
								if _, err := u.ag.AddYunxiaoRepo(u.ctx, linked); err != nil {
									u.showToast("关联失败: " + err.Error())
								} else {
									u.showToast("已关联并监听 " + repo.Name)
								}
							}()
						}
						if ui.Button(c, "SSH").Clicked() {
							mygo.Clipboard.WriteText(repo.SSHURLToRepo)
							u.showToast("已复制克隆地址: " + repo.Name)
						}
					})
				}
			})
		}
	})
}

func (u *appUI) renderConflictsTab(c *ui.Context, th *ui.Theme, conflicts []protocol.ConflictReport, cardBg, cardBorder, subtleBg ui.Color) {
	if len(conflicts) == 0 {
		u.emptyCard(c, th, subtleBg, cardBorder, "风平浪静，今日零冲突", "放心写代码，一旦队友改到同一块逻辑我会立刻变脸喊你")
		return
	}
	for _, item := range conflicts {
		rep := item
		label, accent := conflictStyle(th, rep.Status)
		ui.Column(c).FillWidth().Padding(11, 12).Radius(10).Background(cardBg).Border(1, cardBorder).Gap(6).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
				ui.Text(c, fmt.Sprintf("%s  ↔  %s", rep.SourceName, rep.TargetName)).FontSize(13).Bold().TextColor(th.Text)
				u.pill(c, label, accent, th.Dark)
			})
			ui.Text(c, fmt.Sprintf("%s  ·  %s vs %s", rep.RepoName, rep.SourceBranch, rep.TargetBranch)).
				FontSize(11).TextColor(th.TextMuted)
			summary := rep.Summary
			if rep.Status == protocol.ConflictRunning && rep.Stage != "" {
				summary = rep.Stage
			}
			ui.Text(c, summary).FontSize(12).TextColor(th.Text)
			if rep.Status == protocol.ConflictRunning {
				u.renderLiveLinesBox(c, th, rep.LiveLines)
			}

			if len(rep.TextConflicts) > 0 {
				ui.Column(c).FillWidth().Padding(6, 8).Radius(6).Background(subtleBg).Gap(3).Children(func() {
					for _, tc := range rep.TextConflicts {
						ui.Text(c, fmt.Sprintf("• %s — %s", tc.File, tc.Reason)).FontSize(11).TextColor(th.TextMuted)
					}
				})
			}
			if len(rep.SemanticConflicts) > 0 {
				ui.Column(c).FillWidth().Padding(6, 8).Radius(6).Background(subtleBg).Gap(3).Children(func() {
					for _, sc := range rep.SemanticConflicts {
						ui.Text(c, fmt.Sprintf("• [%s] %s：%s", sc.Severity, sc.Title, sc.Detail)).FontSize(11).TextColor(th.TextMuted)
					}
				})
			}
			if rep.FixPrompt != "" {
				promptText := rep.FixPrompt
				ui.Row(c).FillWidth().Justify(ui.End).Children(func() {
					if ui.Button(c, "复制修复指令").Clicked() {
						mygo.Clipboard.WriteText(promptText)
						u.showToast("已复制修复指令到剪贴板")
					}
				})
			}
		})
	}
}

func (u *appUI) renderReviewsTab(c *ui.Context, th *ui.Theme, st protocol.HubState, cardBg, cardBorder, subtleBg ui.Color) {
	u.sectionHeader(c, th, fmt.Sprintf("代码自检记录 (%d)", len(st.Reviews)), "", nil)
	if len(st.Reviews) == 0 {
		u.emptyCard(c, th, subtleBg, cardBorder, "暂无自检记录", "添加监听项目后，每次 commit 或 WIP 变动会自动触发本机 AI 自检")
	} else {
		maxShow := 8
		if len(st.Reviews) < maxShow {
			maxShow = len(st.Reviews)
		}
		for _, item := range st.Reviews[:maxShow] {
			rep := item
			label, accent := reviewStyle(th, rep.Status)
			ui.Column(c).FillWidth().Padding(11, 12).Radius(10).Background(cardBg).Border(1, cardBorder).Gap(5).Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
					ui.Text(c, fmt.Sprintf("%s  ·  %s", rep.DisplayName, rep.RepoName)).FontSize(13).Bold().TextColor(th.Text)
					u.pill(c, label, accent, th.Dark)
				})
				meta := fmt.Sprintf("%s  ·  %s", rep.Branch, rep.Provider)
				if rep.DurationMs > 0 {
					meta += fmt.Sprintf("  ·  %.1fs", float64(rep.DurationMs)/1000)
				}
				ui.Text(c, meta).FontSize(11).TextColor(th.TextMuted)
				summary := rep.Summary
				if rep.Status == protocol.ReviewRunning && rep.Stage != "" {
					summary = rep.Stage
				}
				ui.Text(c, summary).FontSize(12).TextColor(th.Text)
				if rep.Status == protocol.ReviewRunning {
					u.renderLiveLinesBox(c, th, rep.LiveLines)
				}
				for _, f := range rep.Findings {
					ui.Text(c, fmt.Sprintf("• [%s] %s：%s", f.Severity, f.Title, f.Detail)).FontSize(11).TextColor(th.TextMuted)
				}
				if rep.FixPrompt != "" {
					promptText := rep.FixPrompt
					ui.Row(c).FillWidth().Justify(ui.End).Children(func() {
						if ui.Button(c, "复制修复指令").Clicked() {
							mygo.Clipboard.WriteText(promptText)
							u.showToast("已复制修复指令")
						}
					})
				}
			})
		}
	}

}

func (u *appUI) loadYunxiaoIssues(keyword string) {
	u.mu.Lock()
	u.yxIssuesLoad = true
	u.yxIssuesErr = ""
	fly := u.flyout
	u.mu.Unlock()
	if fly != nil {
		fly.Invalidate()
	}

	items, err := u.ag.SearchYunxiaoWorkItems(u.ctx, keyword)
	u.mu.Lock()
	u.yxIssuesLoad = false
	if err != nil {
		u.yxIssuesErr = err.Error()
	} else {
		u.yxIssues = items
	}
	f := u.flyout
	u.mu.Unlock()
	if f != nil {
		f.Invalidate()
	}
}

func (u *appUI) renderIssuesTab(c *ui.Context, th *ui.Theme, cfg config.Config, cardBg, cardBorder, subtleBg ui.Color) {
	u.mu.RLock()
	loading := u.yxIssuesLoad
	iErr := u.yxIssuesErr
	items := append([]yunxiao.WorkItem(nil), u.yxIssues...)
	showAll := u.yxIssuesShowAll
	u.mu.RUnlock()

	activeStage := u.ag.StageFilter()
	effectiveQuery := func() string {
		if q := strings.TrimSpace(u.yxIssuesSearch); q != "" {
			return q
		}
		if !u.yxIssuesShowAll {
			return activeStage
		}
		return ""
	}

	if !loading && len(items) == 0 && iErr == "" && u.ag.YunxiaoAvailable() {
		go u.loadYunxiaoIssues(effectiveQuery())
	}

	// Build linked issue -> repo name lookup
	linkedRepos := make(map[string]string)
	for _, r := range cfg.Repos {
		if r.LinkedIssueKey != "" {
			linkedRepos[r.LinkedIssueKey] = emptyOr(r.Name, r.Path)
		}
	}

	ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
		inp := ui.TextInput(c, &u.yxIssuesSearch).Placeholder("在当前编号下搜索，或输入关键词...").Grow(1)
		if inp.Submitted() {
			go u.loadYunxiaoIssues(effectiveQuery())
		}
		if ui.Button(c, "搜索").Clicked() {
			go u.loadYunxiaoIssues(effectiveQuery())
		}
		scopeBtn := "仅 " + activeStage
		if showAll {
			scopeBtn = "全部工单"
		}
		if ui.Button(c, scopeBtn).Clicked() {
			u.mu.Lock()
			u.yxIssuesShowAll = !u.yxIssuesShowAll
			u.yxIssues = nil
			u.mu.Unlock()
			go u.loadYunxiaoIssues(effectiveQuery())
		}
		if ui.Button(c, "刷新").Clicked() {
			go u.loadYunxiaoIssues(effectiveQuery())
		}
	})

	if loading {
		u.emptyCard(c, th, subtleBg, cardBorder, "正在通过 aliyun CLI 拉取云效工作项...", "过滤编号: "+emptyOr(effectiveQuery(), "全部"))
		return
	}
	if iErr != "" {
		u.emptyCard(c, th, subtleBg, cardBorder, "拉取云效工作项失败", iErr)
		return
	}
	if len(items) == 0 {
		u.emptyCard(c, th, subtleBg, cardBorder, fmt.Sprintf("当前编号「%s」下暂无云效工单", activeStage), "可用 MCP mesh_create_issue 创建专属任务，或点右上角切换「全部工单」")
		return
	}

	ui.Column(c).FillWidth().Gap(8).Children(func() {
		for _, it := range items {
			item := it
			catColor := th.Accent
			if item.CategoryID == "Bug" {
				catColor = th.Danger
			} else if item.CategoryID == "Task" {
				catColor = th.Success
			}
			typeLabel := emptyOr(item.WorkitemType.Name, item.CategoryID)
			statusLabel := emptyOr(item.Status.DisplayName, item.Status.Name)
			assignee := emptyOr(item.AssignedTo.Name, "未分配")
			linkedRepo := linkedRepos[item.SerialNumber]

			ui.Column(c).FillWidth().Padding(9, 12).Radius(9).Background(cardBg).Border(1, cardBorder).Gap(5).Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Children(func() {
					ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
						ui.Text(c, item.SerialNumber).FontSize(12).Bold().TextColor(ui.Hex("#AF52DE"))
						u.pill(c, typeLabel, catColor, th.Dark)
						if statusLabel != "" {
							u.pill(c, statusLabel, th.TextMuted, th.Dark)
						}
						if linkedRepo != "" {
							u.pill(c, "已关联 "+linkedRepo, th.Success, th.Dark)
						}
					})
					ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
						ui.Box(c).Size(20, 20).Radius(10).Background(peerAvatarColor(assignee)).Center().Children(func() {
							ui.Text(c, peerInitial(assignee)).FontSize(9.5).Bold().TextColor(ui.Hex("#FFFFFF"))
						})
						ui.Text(c, assignee).FontSize(11).TextColor(th.TextMuted)
						if linkedRepo != "" {
							iKey := item.SerialNumber
							if ui.Button(c, "取消关联").Clicked() {
								if err := u.ag.UnlinkIssueFromRepo(iKey); err != nil {
									u.showToast(err.Error())
								} else {
									u.showToast("已取消关联 " + iKey)
								}
							}
						} else {
							if ui.Button(c, "关联到看板").Clicked() {
								if err := u.ag.LinkIssueToRepo("", item); err != nil {
									u.showToast(err.Error())
								} else {
									u.activeTab = 0
									u.showToast("已将 " + item.SerialNumber + " 关联为看板任务卡")
								}
							}
						}
						if item.WebURL != "" {
							url := item.WebURL
							if ui.Button(c, "打开").Clicked() {
								_ = mygo.Shell.OpenExternal(url)
							}
						}
					})
				})
				ui.Text(c, truncateHead(item.Subject, 84)).FontSize(12).TextColor(th.Text)
			})
		}
	})
}

func (u *appUI) renderLogsTab(c *ui.Context, th *ui.Theme, st protocol.HubState, cardBg, cardBorder, subtleBg ui.Color) {
	ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
		ui.Text(c, fmt.Sprintf("实时运行日志 (%d)", len(st.Logs))).FontSize(11.5).Bold().TextColor(th.TextMuted)
		ui.Row(c).Gap(6).Children(func() {
			if ui.Button(c, "复制").Clicked() {
				mygo.Clipboard.WriteText(strings.Join(st.Logs, "\n"))
				u.showToast("已复制全部运行日志")
			}
			if ui.Button(c, "清空").Clicked() {
				u.ag.ClearLogs()
				u.showToast("已清空日志")
			}
		})
	})

	if len(st.Logs) == 0 {
		u.emptyCard(c, th, subtleBg, cardBorder, "暂无运行日志", "队友上下线、commit 自检、护盘对比和飞书回调记录都会实时显示在这里")
		return
	}
	ui.Column(c).FillWidth().Padding(10, 12).Radius(10).Background(cardBg).Border(1, cardBorder).Gap(5).Children(func() {
		maxLogs := 60
		if len(st.Logs) < maxLogs {
			maxLogs = len(st.Logs)
		}
		for _, line := range st.Logs[:maxLogs] {
			ui.Text(c, line).FontSize(11).TextColor(th.TextMuted)
		}
	})
}

func (u *appUI) renderSettingsTab(c *ui.Context, th *ui.Theme, cfg config.Config, cardBg, cardBorder ui.Color) {
	if !u.stageFilterInit {
		u.stageFilterDraft = u.ag.StageFilter()
		u.stageFilterInit = true
	}
	if !u.stageChatInit {
		u.stageChatDraft = u.ag.StageFeishuChat(u.stageFilterDraft)
		u.stageChatInit = true
	}
	saveStageCode := func() {
		u.ag.SetStageFilter(u.stageFilterDraft)
		u.stageFilterDraft = u.ag.StageFilter()
		u.stageChatDraft = u.ag.StageFeishuChat(u.stageFilterDraft)
		u.mu.Lock()
		u.yxIssues = nil
		u.mu.Unlock()
		go u.syncIdentityAndIssues()
		u.showToast("已保存全局项目编号「" + u.stageFilterDraft + "」并刷新看板与工单")
	}
	saveStageChat := func() {
		u.ag.SetStageFeishuChat(u.stageFilterDraft, u.stageChatDraft)
		u.stageChatDraft = u.ag.StageFeishuChat(u.stageFilterDraft)
		u.showToast("已将项目「" + u.stageFilterDraft + "」绑定到飞书群并同步团队")
	}

	u.sectionHeader(c, th, "全局项目编号 & 绑定飞书群", "", nil)
	ui.Column(c).FillWidth().Padding(10, 12).Radius(10).Background(cardBg).Border(1, cardBorder).Gap(6).Children(func() {
		ui.Text(c, "看板只展示包含此编号的云效工单与任务卡，并自动通过个人 lark-cli 监听该编号对应的飞书研发群。").
			FontSize(11).TextColor(th.TextMuted)
		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
			inp := ui.TextInput(c, &u.stageFilterDraft).Placeholder("项目编号，如 [汇付] / [MeshBot]").Grow(1)
			if inp.Submitted() {
				saveStageCode()
			}
			if ui.PrimaryButton(c, "保存编号").Clicked() {
				saveStageCode()
			}
		})
		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
			inpChat := ui.TextInput(c, &u.stageChatDraft).Placeholder("该编号关联的飞书群 ID (oc_xxx)").Grow(1)
			if inpChat.Submitted() {
				saveStageChat()
			}
			if ui.Button(c, "绑定飞书群").Clicked() {
				saveStageChat()
			}
		})
		listenText := "⚪ 未检测到本机 lark-cli（安装登录后可免建 Bot 实时监听本群）"
		listenColor := th.TextMuted
		if u.ag.LarkCLIListening() {
			listenText = "🟢 个人 lark-cli 实时监听中（收到 @你/@机器人 自动同步到任务卡）"
			listenColor = th.Success
		}
		ui.Text(c, listenText).FontSize(10.5).TextColor(listenColor)
	})

	u.sectionHeader(c, th, "处理策略", "", nil)
	ui.Column(c).FillWidth().Padding(4, 12).Radius(10).Background(cardBg).Border(1, cardBorder).Children(func() {
		u.switchRow(c, th, "自动单人代码自检", "commit 后由本机 AI CLI 审查", cfg.AutoSelfReview, func() {
			u.ag.UpdatePolicy(func(c *config.Config) { c.AutoSelfReview = !c.AutoSelfReview })
		})
		ui.Divider(c)
		u.switchRow(c, th, "自动循环修复自检问题 (auto_fix)", fmt.Sprintf("发现问题自动原地修复并复检（最多 %d 轮）", cfg.MaxFixRounds), cfg.AutoFix, func() {
			u.ag.UpdatePolicy(func(c *config.Config) { c.AutoFix = !c.AutoFix })
		})
		ui.Divider(c)
		u.switchRow(c, th, "自动护盘跨人冲突检测", "收到队友广播时零侵入对比冲突", cfg.AutoGuardCheck, func() {
			u.ag.UpdatePolicy(func(c *config.Config) { c.AutoGuardCheck = !c.AutoGuardCheck })
		})
		ui.Divider(c)
		u.switchRow(c, th, "L2 AI 语义/接口冲突分析", "关闭时仅跑毫秒级 L1 文本预检", cfg.AutoSemanticCheck, func() {
			u.ag.UpdatePolicy(func(c *config.Config) { c.AutoSemanticCheck = !c.AutoSemanticCheck })
		})
		ui.Divider(c)
		u.switchRow(c, th, "监听未提交 WIP 改动", fmt.Sprintf("防抖 %ds，停手后再触发分析", cfg.WIPDebounceSec), cfg.EnableWIPWatch, func() {
			u.ag.UpdatePolicy(func(c *config.Config) { c.EnableWIPWatch = !c.EnableWIPWatch })
		})
		ui.Divider(c)
		u.switchRow(c, th, "飞书群推送多人协调", "优先走个人 lark-cli，仅推送跨人冲突与需拍板事项", cfg.Feishu.Enabled, func() {
			u.ag.UpdatePolicy(func(c *config.Config) { c.Feishu.Enabled = !c.Feishu.Enabled })
		})
		ui.Divider(c)
		u.switchRow(c, th, "飞书 @我/@机器人 自动触发修复", "收到群反馈时自动唤醒对应 Agent 排查并修复", cfg.Feishu.AutoFixOnMention, func() {
			u.ag.UpdatePolicy(func(c *config.Config) { c.Feishu.AutoFixOnMention = !c.Feishu.AutoFixOnMention })
		})
	})

	u.sectionHeader(c, th, "本地 AI CLI", "", nil)
	if !u.modelInit {
		u.modelDraft = cfg.ReviewModel
		u.modelInit = true
	}
	ui.Column(c).FillWidth().Padding(10, 12).Radius(10).Background(cardBg).Border(1, cardBorder).Gap(10).Children(func() {
		selected := cfg.AICLI
		opts := []string{"auto", "codex", "claude", "agy", "pi", "opencode", "gemini", "mock", "disabled"}
		ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
			ui.Column(c).Gap(2).Children(func() {
				ui.Text(c, "审查引擎").FontSize(12.5).Bold().TextColor(th.Text)
				ui.Text(c, "当前解析: "+u.ag.ResolvedAIProvider()).FontSize(11).TextColor(th.TextMuted)
			})
			if ui.Select(c, &selected, opts).Changed() {
				u.ag.SetAICLI(selected)
				u.showToast("已切换 AI CLI: " + selected)
			}
		})

		ui.Divider(c)

		// Custom Model Input
		ui.Column(c).FillWidth().Gap(5).Children(func() {
			ui.Text(c, "自定义模型（留空使用 CLI 默认模型）").FontSize(11.5).TextColor(th.TextMuted)
			saveModel := func() {
				trimmed := strings.TrimSpace(u.modelDraft)
				u.modelDraft = trimmed
				u.ag.UpdatePolicy(func(c *config.Config) { c.ReviewModel = trimmed })
				if trimmed == "" {
					u.showToast("已恢复使用 CLI 默认模型")
				} else {
					u.showToast("已保存自定义模型: " + trimmed)
				}
			}
			ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
				inp := ui.TextInput(c, &u.modelDraft).Placeholder("例如 gpt-6.2-sol / claude-sonnet-4-5").Grow(1)
				if inp.Submitted() {
					saveModel()
				}
				if ui.Button(c, "保存").Clicked() {
					saveModel()
				}
			})
		})

		// Reasoning Effort + Fallback CLI
		effort := emptyOr(cfg.ReasoningEffort, "medium")
		effortOpts := []string{"low", "medium", "high"}
		ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
			ui.Text(c, "推理强度").FontSize(12).TextColor(th.Text)
			if ui.Select(c, &effort, effortOpts).Changed() {
				u.ag.UpdatePolicy(func(c *config.Config) { c.ReasoningEffort = effort })
				u.showToast("推理强度已设为: " + effort)
			}
		})

		fb := cfg.FallbackAgent
		if fb == "" {
			fb = "无"
		}
		fbOpts := []string{"无", "codex", "claude", "agy", "pi", "opencode", "gemini"}
		ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
			ui.Text(c, "失败兜底 CLI").FontSize(12).TextColor(th.Text)
			if ui.Select(c, &fb, fbOpts).Changed() {
				val := fb
				if val == "无" {
					val = ""
				}
				u.ag.UpdatePolicy(func(c *config.Config) { c.FallbackAgent = val })
				u.showToast("兜底 CLI 已设为: " + fb)
			}
		})

		ui.Text(c, fmt.Sprintf("并发上限 %d  ·  超时 %ds  ·  Diff 上限 %d 字符", cfg.Concurrency, cfg.AITimeoutSec, cfg.MaxDiffChars)).
			FontSize(11).TextColor(th.TextMuted)
	})

	u.sectionHeader(c, th, "工具与调试", "", nil)
	ui.Column(c).FillWidth().Gap(8).Children(func() {
		ui.Row(c).FillWidth().Gap(8).Children(func() {
			if ui.Button(c, "测试桌面通知").Grow(1).Clicked() {
				go sendDesktopNotification(&protocol.Notification{
					ID:       "test-local",
					Title:    "MeshBot 本机提醒正常",
					Subtitle: "状态栏通知测试",
					Body:     "单人自检与跨人冲突提醒都会在这里弹出",
				})
				u.showToast("已发送桌面通知")
			}
			if ui.Button(c, "测试飞书卡片").Grow(1).Clicked() {
				go func() {
					if err := u.ag.TestFeishu(u.ctx); err != nil {
						u.showToast("飞书发送失败: " + err.Error())
					} else {
						u.showToast("飞书测试卡片已发送")
					}
				}()
			}
			if ui.Button(c, "同步 Skill/MCP/规则").Grow(1).Clicked() {
				go func() {
					res := bootstrap.SyncAgentIntegrations()
					if len(res.Errors) > 0 {
						u.showToast("部分同步失败: " + res.Errors[0])
					} else {
						u.showToast(fmt.Sprintf("已同步 Skill(%d) MCP(%d) 规则(%d)", res.SkillsUpdated, res.MCPUpdated, res.RulesUpdated))
					}
				}()
			}
		})
		ui.Row(c).FillWidth().Gap(8).Children(func() {
			if ui.Button(c, "扫描内网 Hub").Grow(1).Clicked() {
				go func() {
					if ann, err := u.ag.DiscoverAndConnectHub(u.ctx); err != nil {
						u.showToast("未发现内网 Hub")
					} else {
						u.showToast("已连接 Hub: " + ann.HubURL)
					}
				}()
			}
			if ui.Button(c, "复制 Hub 地址").Grow(1).Clicked() {
				addr := cfg.HubURL
				if cfg.EmbedHub {
					addr = "http://" + guessLANAddress(cfg.HubListenAddr)
				}
				mygo.Clipboard.WriteText(addr)
				u.showToast("已复制 Hub 地址")
			}
			if ui.Button(c, "打开 config.json").Grow(1).Clicked() {
				_ = mygo.Shell.OpenPath(u.ag.ConfigPath())
			}
		})
	})

	// Version & In-App Updater Card
	u.sectionHeader(c, th, "版本与更新", "", nil)
	u.mu.RLock()
	checking := u.checkingUpd
	applying := u.applyingUpd
	updRes := u.updateRes
	updErr := u.updateErr
	u.mu.RUnlock()

	ui.Column(c).FillWidth().Padding(10, 12).Radius(10).Background(cardBg).Border(1, cardBorder).Gap(8).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
			ui.Column(c).Gap(2).Children(func() {
				ui.Text(c, "MeshBot "+updater.CurrentLabel()).FontSize(12.5).Bold().TextColor(th.Text)
				sub := "点击右侧检查 GitHub 最新版本"
				subColor := th.TextMuted
				switch {
				case applying:
					sub = "正在拉取代码并重新编译 MeshBot.app..."
					subColor = th.Accent
				case checking:
					sub = "正在检查更新..."
					subColor = th.Accent
				case updErr != "":
					sub = updErr
					subColor = th.Danger
				case updRes != nil:
					sub = updRes.Summary
					if updRes.HasUpdate {
						subColor = th.Warning
					} else {
						subColor = th.Success
					}
				}
				ui.Text(c, sub).FontSize(11).TextColor(subColor)
			})
		})

		ui.Row(c).FillWidth().Gap(8).Children(func() {
			checkLabel := "检查更新"
			if checking {
				checkLabel = "检查中..."
			}
			if ui.Button(c, checkLabel).Grow(1).Clicked() && !checking && !applying {
				go u.runUpdateCheck(true)
			}

			if updRes != nil && updRes.HasUpdate {
				updLabel := "立即更新并重启"
				if applying {
					updLabel = "更新编译中..."
				}
				if ui.PrimaryButton(c, updLabel).Grow(1).Clicked() && !applying {
					u.runApplyUpdate()
				}
			}
		})
	})
}

func (u *appUI) sectionHeader(c *ui.Context, th *ui.Theme, title, actionLabel string, onAction func()) {
	ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
		ui.Text(c, title).FontSize(11.5).Bold().TextColor(th.TextMuted)
		if actionLabel != "" && onAction != nil {
			if ui.Button(c, actionLabel).Clicked() {
				onAction()
			}
		}
	})
}

func (u *appUI) switchRow(c *ui.Context, th *ui.Theme, title, desc string, val bool, toggle func()) {
	v := val
	ui.Row(c).FillWidth().Padding(8, 0).AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(10).Children(func() {
		ui.Column(c).Gap(1).Grow(1).Children(func() {
			ui.Text(c, title).FontSize(12.5).TextColor(th.Text)
			ui.Text(c, desc).FontSize(10.5).TextColor(th.TextMuted)
		})
		if ui.Switch(c, &v).Clicked() {
			toggle()
		}
	})
}

var avatarPalette = []ui.Color{
	ui.Hex("#3B82F6"),
	ui.Hex("#10B981"),
	ui.Hex("#F59E0B"),
	ui.Hex("#8B5CF6"),
	ui.Hex("#EC4899"),
	ui.Hex("#06B6D4"),
}

func peerAvatarColor(name string) ui.Color {
	sum := 0
	for _, r := range name {
		sum += int(r)
	}
	return avatarPalette[sum%len(avatarPalette)]
}

func peerInitial(name string) string {
	r := []rune(strings.TrimSpace(name))
	if len(r) == 0 {
		return "?"
	}
	return strings.ToUpper(string(r[0]))
}

func (u *appUI) renderAvatarStrip(c *ui.Context, th *ui.Theme, peers []protocol.PeerInfo, selfID string, maxShow int, clickable bool) {
	show := peers
	extra := 0
	if len(peers) > maxShow {
		show = peers[:maxShow]
		extra = len(peers) - maxShow
	}
	ui.Row(c).Gap(4).AlignItems(ui.Center).Children(func() {
		for _, p := range show {
			peer := p
			bg := peerAvatarColor(peer.DisplayName)
			ring := ui.RGBA(142, 142, 147, 0.55)
			if peer.Online {
				ring = th.Success
			} else {
				bg.A = 140
			}
			if clickable && u.selPeerID == peer.PeerID {
				ring = th.Accent
			}
			box := ui.Box(c).Size(24, 24).Radius(12).Background(bg).Border(1.5, ring).Center().Children(func() {
				ui.Text(c, peerInitial(peer.DisplayName)).FontSize(11).Bold().TextColor(ui.Hex("#FFFFFF"))
			})
			if clickable && box.Clicked() {
				if u.selPeerID == peer.PeerID {
					u.selPeerID = ""
				} else {
					u.selPeerID = peer.PeerID
				}
			}
		}
		if extra > 0 {
			ui.Box(c).Size(24, 24).Radius(12).Background(ui.RGBA(142, 142, 147, 0.38)).Center().Children(func() {
				ui.Text(c, fmt.Sprintf("+%d", extra)).FontSize(10).Bold().TextColor(th.Text)
			})
		}
	})
}

func latestReviewForRepo(reviews []protocol.ReviewReport, repoID, repoName string) *protocol.ReviewReport {
	for i := range reviews {
		if (repoID != "" && reviews[i].RepoID == repoID) || (repoName != "" && reviews[i].RepoName == repoName) {
			return &reviews[i]
		}
	}
	return nil
}

func peersOnRepo(peers []protocol.PeerInfo, repoID, repoName string) []protocol.PeerInfo {
	var out []protocol.PeerInfo
	for _, p := range peers {
		for _, r := range p.Repos {
			if (repoID != "" && r.RepoID == repoID) || (repoName != "" && r.RepoName == repoName) {
				out = append(out, p)
				break
			}
		}
	}
	return out
}

func (u *appUI) renderLiveLinesBox(c *ui.Context, th *ui.Theme, lines []string) {
	if len(lines) == 0 {
		return
	}
	termBg := ui.RGBA(0, 0, 0, 0.28)
	if !th.Dark {
		termBg = ui.RGBA(0, 0, 0, 0.06)
	}
	ui.Column(c).FillWidth().Padding(6, 8).Radius(6).Background(termBg).Gap(2).Children(func() {
		for _, ln := range lines {
			ui.Text(c, "> "+truncateHead(ln, 76)).FontSize(10).TextColor(th.TextMuted)
		}
	})
}

func (u *appUI) emptyCard(c *ui.Context, th *ui.Theme, bg, border ui.Color, title, desc string) {
	ui.Column(c).FillWidth().Padding(16).Radius(10).Background(bg).Border(1, border).
		AlignItems(ui.Center).Gap(4).Children(func() {
		ui.Text(c, title).FontSize(12.5).TextColor(th.Text)
		ui.Text(c, desc).FontSize(11).TextColor(th.TextMuted)
	})
}

func (u *appUI) pill(c *ui.Context, text string, accent ui.Color, dark bool) {
	bg := accent
	bg.A = 46
	if !dark {
		bg.A = 36
	}
	ui.Box(c).Padding(2, 8).Radius(99).Background(bg).Children(func() {
		ui.Text(c, text).FontSize(10.5).Bold().TextColor(accent)
	})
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
		return " 离线", "MeshBot 未连接到内网 Hub"
	}
	if st.Paused {
		return " 暂停", "MeshBot 自动检测已暂停"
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
		return fmt.Sprintf(" !%d", conflictCount),
			fmt.Sprintf("MeshBot: %d 人在线，发现 %d 处跨人冲突", onlinePeers, conflictCount)
	}
	if runningCount > 0 {
		return " …",
			fmt.Sprintf("MeshBot: %d 人在线，Bot 正在评审/检测冲突", onlinePeers)
	}
	return fmt.Sprintf(" %d", onlinePeers),
		fmt.Sprintf("MeshBot: %d 人在线，当前无冲突", onlinePeers)
}

func (u *appUI) pokeMascot() {
	lines := []string{
		"别戳啦，我在认真帮你盯着队友呢",
		"护盘能量 100%，放心大胆写代码",
		"一旦有冲突我会立刻惊呆变脸提醒你",
		"今天也要优雅地零冲突合并代码",
		"小黄脸在线值班中，随时待命",
	}
	u.mu.Lock()
	idx := u.pokeCount % len(lines)
	u.pokeCount++
	u.mu.Unlock()
	u.showToast(lines[idx])
}

func moodForState(st protocol.HubState) MascotMood {
	if !st.Connected || st.Paused {
		return MoodSleepy
	}
	for _, c := range latestConflictsPerPair(st.Conflicts) {
		if c.Status == protocol.ConflictText || c.Status == protocol.ConflictSemantic || c.Status == protocol.ConflictBoth {
			return MoodShocked
		}
	}
	if hasRunningTasks(st) {
		return MoodThinking
	}
	return MoodHappy
}

func mascotEmoji(m MascotMood) string {
	switch m {
	case MoodThinking:
		return "🧐"
	case MoodShocked:
		return "😱"
	case MoodSleepy:
		return "😴"
	default:
		return "😊"
	}
}

func statusDotColor(th *ui.Theme, st protocol.HubState) ui.Color {
	if !st.Connected {
		return th.TextMuted
	}
	if st.Paused {
		return th.Warning
	}
	for _, c := range latestConflictsPerPair(st.Conflicts) {
		if c.Status == protocol.ConflictText || c.Status == protocol.ConflictSemantic || c.Status == protocol.ConflictBoth {
			return th.Danger
		}
	}
	return th.Success
}

func statusLabel(st protocol.HubState) string {
	if !st.Connected {
		return "离线"
	}
	if st.Paused {
		return "已暂停"
	}
	return "运行中"
}

func conflictStyle(th *ui.Theme, s protocol.ConflictStatus) (string, ui.Color) {
	switch s {
	case protocol.ConflictRunning:
		return "检测中", th.Accent
	case protocol.ConflictClean:
		return "无冲突", th.Success
	case protocol.ConflictText:
		return "文本冲突", th.Danger
	case protocol.ConflictSemantic:
		return "语义冲突", th.Warning
	case protocol.ConflictBoth:
		return "双重冲突", th.Danger
	default:
		return "异常", th.TextMuted
	}
}

func reviewStyle(th *ui.Theme, s protocol.ReviewStatus) (string, ui.Color) {
	switch s {
	case protocol.ReviewRunning:
		return "审查中", th.Accent
	case protocol.ReviewPass:
		return "通过", th.Success
	case protocol.ReviewWarn:
		return "有建议", th.Warning
	case protocol.ReviewIssues:
		return "需修改", th.Danger
	case protocol.ReviewNeedsDecision:
		return "需拍板", ui.Hex("#AF52DE")
	default:
		return "异常", th.TextMuted
	}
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

func collectRunningTasks(st protocol.HubState) ([]protocol.ReviewReport, []protocol.ConflictReport) {
	var revs []protocol.ReviewReport
	for _, r := range st.Reviews {
		if r.Status == protocol.ReviewRunning {
			revs = append(revs, r)
		}
	}
	var confs []protocol.ConflictReport
	for _, c := range st.Conflicts {
		if c.Status == protocol.ConflictRunning {
			confs = append(confs, c)
		}
	}
	return revs, confs
}

func hasRunningTasks(st protocol.HubState) bool {
	revs, confs := collectRunningTasks(st)
	return len(revs) > 0 || len(confs) > 0
}

func countEnabledRepos(repos []config.RepoConfig) int {
	n := 0
	for _, r := range repos {
		if r.IsEnabled() {
			n++
		}
	}
	return n
}

func truncatePath(p string, maxRunes int) string {
	r := []rune(p)
	if len(r) <= maxRunes {
		return p
	}
	return "…" + string(r[len(r)-maxRunes:])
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
