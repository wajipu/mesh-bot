# MeshBot 开发指南 (AGENTS.md)

## 架构概览

MeshBot 是纯 Go（零 cgo）内网多人协同评审与冲突检测工具：
- `cmd/mesh-bot/main.go`：统一入口（`app` MyGo 状态栏、`hub`、`daemon`、`init`、`import-koklam`、`trigger`、`status`）。
- `internal/hub`：轻量 HTTP + SSE 内网协调器（在线表、事件广播、离线快照兜底）。
- `internal/agent`：每人本机守护进程（监听仓库、单人自检、护盘冲突检测、防抖/过滤策略、历史持久化、本地控制 API）。
- `internal/gitops`：零侵入 Git 引擎（`git merge-tree` / 隔离临时 worktree 补丁预检、不污染本地工作区、`post-commit` Hook 安装）。
- `internal/ai`：本地 AI CLI 执行器（`codex` / `claude` / `agy` / `pi` / `opencode` / `gemini` / `custom_agents` + `fallback_agent`）。
- `internal/trayapp`：基于 `github.com/egoist/mygo` 的纯 Go 原生顶部状态栏界面（不使用 SwiftUI、不使用 Web 看板）。
- `internal/config`：配置文件（`~/.mesh-bot/config.json`）与处理策略。
- `skills/mesh-bot/SKILL.md`：供 AI Coding Agent 使用的 MeshBot Skill。

## 开发约束

1. **保持纯 Go + MyGo（无 cgo、无 SwiftUI）**：状态栏交互全部使用 `github.com/egoist/mygo` 原生 API。
2. **零工作区污染**：`internal/gitops.CheckTextConflicts` 绝不能修改、checkout 或暂存用户本地工作区和 index。
3. **验证命令**：改动后必须执行：
   ```bash
   go build -o bin/mesh-bot ./cmd/mesh-bot
   ./scripts/build-app.sh
   go test -v ./...
   ```
