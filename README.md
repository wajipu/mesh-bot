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

## 系统架构

```mermaid
flowchart TB
    subgraph DevA["开发者 A 本机 (队长 / 可内嵌 Hub)"]
        A_IDE["开发 Agent / Git<br/>(Antigravity / Claude / Codex)"]
        A_MCP["MeshBot MCP (stdio)<br/>review / create_mr / stage"]
        A_BOT["A 的 MeshBot Daemon<br/>+ MyGo 原生状态栏"]
        A_AI["A 本机 AI CLI<br/>(codex / claude / agy)"]
        HUB["轻量内网 Hub (:19810 HTTP+SSE)<br/>+ UDP :19819 自动发现"]
        A_IDE <--> A_MCP <--> A_BOT
        A_BOT -->|"① 谁提交，谁自检"| A_AI
        A_BOT <-->|"快照广播 / 状态同步"| HUB
    end

    subgraph DevB["开发者 B / C 本机 (内网队友)"]
        B_BOT["B 的 MeshBot Daemon<br/>+ MyGo 原生状态栏"]
        B_L1["L1 零侵入文本预检<br/>(git merge-tree / 临时 worktree)"]
        B_L2["L2 AI 语义/接口冲突分析"]
        B_BOT --> B_L1 --> B_L2
    end

    subgraph External["外部协同平台"]
        YX["阿里云云效 (众流组织)<br/>Codeup MR + Projex 工单评论"]
        FS["飞书研发群机器人<br/>(仅多人冲突 / 需拍板 / 阶段同步)"]
    end

    HUB <-->|"② 谁在写，谁护盘 (LAN / SSH)"| B_BOT
    A_BOT -->|"③ 写审查评论 / PASS 后提 MR 暂停"| YX
    HUB -->|"④ 多人协调卡片 + 回调"| FS
```

### 核心设计原则
| 层级 | 职责 | 关键技术 |
| --- | --- | --- |
| **内网调度层 (`internal/hub`, `internal/discovery`)** | 在线节点发现、变更快照广播、离线兜底预检、飞书群去重推送 | HTTP + SSE + UDP `:19819` 局域网自动发现 |
| **本机 Bot 层 (`internal/agent`, `internal/gitops`, `internal/ai`)** | 监听 `post-commit`/WIP、单飞去重自检、零侵入 L1 文本 + L2 语义护盘 | 纯 Go、`git merge-tree`/隔离 worktree、多 AI CLI 适配与兜底 |
| **交互与状态栏层 (`internal/trayapp`)** | 顶部菜单栏动画小图标 + 3 列任务看板（任务→参与人→最近提交→Bot 回复） | **MyGo (`mygo/ui`)** 纯 Go 原生 macOS Popover（零 Web、零 SwiftUI、零 cgo） |
| **Agent 协议层 (`internal/mcp`)** | 对接 Antigravity / Claude Code / Codex 实现审查与 MR 闭环 | 标准 stdio MCP Server（9 个工具） |
| **云效 & 飞书集成层 (`internal/yunxiao`, `internal/notify`)** | 拉取仓库/分支/工单、自动写审查评论、PASS 后提 MR 暂停、飞书长连接卡片回调 | `aliyun devops` CLI + 飞书官方 `oapi-sdk-go/v3` |

## 内网队友 30 秒一键安装（推荐）

公司内网同事直接从**云效 Codeup（众流组织内公开）**克隆并运行一键脚本，即可自动完成：**编译 `MeshBot.app` + 安装 Skill + 注册 `mesh-bot` MCP + 写入全局协同规则（Antigravity / Claude Code / Codex）+ 自动发现局域网 Hub**：

```bash
git clone git@codeup.aliyun.com:63043643cb9d006848793bd7/mesh-bot.git
cd mesh-bot
./scripts/install-team.sh
open dist/MeshBot.app
```

- 云效仓库地址：`https://codeup.aliyun.com/63043643cb9d006848793bd7/mesh-bot`（组织 ID：`63043643cb9d006848793bd7`）
- 局域网内打开 `MeshBot.app` 后会自动通过 UDP `:19819` 发现队长机的内网 Hub，无需手动填 IP；也可点击状态栏 **「项目」→「从云效选择」** 一键勾选本机已有仓库。

### 规则与 Skill 文件
- 全局团队规则模板：[rules/MESH_BOT_RULE.md](rules/MESH_BOT_RULE.md)（暂不自动建单 → 提交 WIP/commit 审查并自动评论云效工单 → 返回修复项交给开发 Agent → `PASS` 后向开发分支提 MR 即暂停）
- Agent Skill 源文件：[skills/mesh-bot/SKILL.md](skills/mesh-bot/SKILL.md)
- 仅安装 Skill：`./scripts/install-skill.sh`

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



