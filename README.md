<p align="center">
  <img src="assets/logo.png" width="128" alt="MeshBot Logo" />
</p>

# MeshBot — 内网多人实时协同评审与冲突检测 Bot（MyGo 状态栏版）

**MeshBot** 是一个面向内网多人协作的全新分布式 Bot 系统：
- **架构**：轻量内网 Hub（状态广播 + 离线快照兜底）+ **每人自带本机 Bot**（纯 Go 单二进制 + **MyGo** 原生顶部状态栏，无 Web 页面、无 cgo）。
- **谁提交，谁自检**：A 本地 `commit`（或 WIP 改动）后，**A 的 Bot** 用 A 本机的 AI CLI（`claude` / `codex` / `gemini` / `opencode`）立即做代码质量自检。
- **谁在写，谁护盘**：Hub 实时广播 A 的变更快照给内网在线的 B、C，**B/C 各自的 Bot** 在本机零侵入执行：
  - **L1 文本合并冲突预检**（`git merge-tree` / 隔离临时 worktree，不碰、不弄脏任何人的工作区，支持未 push commit 与未提交 WIP）。
  - **L2 AI 语义/接口冲突分析**（即使没改同一行，A 改了函数签名/字段影响 B 的本地调用也能提前预警，并生成一键可复制给 AI Agent 的修复指令）。
- **状态栏直看 + 原生通知**：顶部状态栏实时显示在线人数、冲突红绿灯，发现冲突弹 macOS 系统通知。

## 构建

```bash
cd /Users/wajipu/Documents/company_project/mesh-bot
go build -o bin/mesh-bot ./cmd/mesh-bot
```

## 快速上手

### 1. 队长（本机内嵌启动 Hub + MyGo 状态栏）

```bash
./bin/mesh-bot app --name Alice --embed-hub --repo /path/to/your/repo
```

点击顶部状态栏 → **📋 复制内网 Hub 连接地址** 发给队友。

### 2. 队友接入（两种方式任选）

- **方式 A：局域网直连**
  ```bash
  ./bin/mesh-bot app --name Bob --hub http://192.168.1.10:19810 --repo /path/to/your/repo
  ```
- **方式 B：通过 SSH 端口转发接入（跨网段 / 已有 SSH 互通）**
  ```bash
  ssh -fNT -L 19810:127.0.0.1:19810 alice@192.168.1.10
  ./bin/mesh-bot app --name Bob --hub http://127.0.0.1:19810 --repo /path/to/your/repo
  ```

### 3. 其他常用命令

```bash
# 仅运行无界面 Hub（可放内网 Linux/Mac 服务器）
./bin/mesh-bot hub --listen :19810

# 仅运行无界面 Agent Daemon（适合远程 SSH 开发机）
./bin/mesh-bot daemon --name Charlie --hub http://192.168.1.10:19810 --repo /path/to/repo

# 终端查看当前在线队友、自检与冲突状态
./bin/mesh-bot status

# 手动触发一次自检 + 全员冲突检测
./bin/mesh-bot trigger
```

## 内网队友 30 秒一键安装（推荐）

只需克隆本仓库并执行一键安装脚本，即可自动完成：**编译 `MeshBot.app` + 安装 Skill + 注册 `mesh-bot` MCP + 写入全局协同规则（Antigravity / Claude Code / Codex）+ 自动发现局域网 Hub**：

```bash
git clone https://github.com/wajipu/mesh-bot.git
cd mesh-bot
./scripts/install-team.sh
open dist/MeshBot.app
```

> 局域网内打开 `MeshBot.app` 后会自动通过 UDP `:19819` 发现队长机的内网 Hub，无需手动填 IP；也可点击状态栏 **「项目」→「从云效选择」** 一键勾选本机已有仓库。

### 规则与 Skill 文件
- 全局团队规则模板：[rules/MESH_BOT_RULE.md](rules/MESH_BOT_RULE.md)（暂不自动建单 → 提交 WIP/commit 审查并自动评论云效工单 → 返回修复项交给开发 Agent → `PASS` 后向开发分支提 MR 即暂停）
- Agent Skill 源文件：[skills/mesh-bot/SKILL.md](skills/mesh-bot/SKILL.md)
- 仅安装 Skill：`./scripts/install-skill.sh`

