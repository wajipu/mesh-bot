---
name: mesh-bot
description: 内网多人实时协同代码评审与零侵入冲突检测（MeshBot）。当用户需要启动或接入内网 MeshBot 状态栏/Hub/SSH 隧道、检查当前本地 commit 或未提交 WIP 是否与在线队友存在文本或语义/接口冲突、触发本地 AI CLI 代码自检、查看队友在线状态与冲突报告，或调整 MeshBot 处理策略（防抖、忽略分支/文件、兜底 Agent、自定义 CLI）时使用。不用于 GitHub PR 远端合并评审（走 koklam-pr-bot）。
---

# MeshBot 使用与协作指南

MeshBot 采用「**轻量内网 Hub + 每人自带本机 Bot（MyGo 状态栏）**」架构：
- **谁提交，谁自检**：提交者本机 Bot 用自己的 AI CLI 做代码质量自检。
- **谁在写，谁护盘**：在线队友各自的 Bot 收到变更广播后，在各自本机零侵入做 **L1 文本合并预检** + **L2 AI 语义/接口冲突分析**，并实时回报。

## 1. 查询当前冲突与自检状态（Agent 常用）

当用户问「我现在的改动和谁冲突了」「队友在改什么」「刚才 Bot 自检结果是什么」时，优先直接查询本机 MeshBot API 或运行 `status`：

```bash
# 方式 A：CLI 概览
mesh-bot status

# 方式 B：查询结构化 JSON（获取完整冲突文件、语义冲突详情与 fix_prompt）
curl -sS http://127.0.0.1:19820/api/v1/state
```

- 拿到 `conflicts` 中 `status` 为 `text_conflict` / `semantic_conflict` / `both` 的条目后，优先向用户指出**冲突队友、分支、具体文件/接口**，并结合 `fix_prompt` 直接提出或执行适配方案。
- 拿到 `reviews` 中 `status` 为 `issues`（需修改）或 `needs_decision`（需拍板）的条目后，逐项定位修复或请用户拍板。

## 2. MCP Server 与团队标准闭环（推荐接入本地 Agent）

MeshBot 内置纯 Go stdio MCP Server（运行 `./scripts/install-team.sh` 可一键注册到 Antigravity / Claude Code / Codex 并写入全局规则）：

```json
{
  "mcpServers": {
    "mesh-bot": {
      "command": "/path/to/mesh-bot/dist/MeshBot.app/Contents/MacOS/mesh-bot",
      "args": ["mcp"]
    }
  }
}
```

- 暴露 9 个工具：
  - `mesh_review_local(repo_path, agent_session, wait=true)`：触发本机自检与跨人护盘，`wait=true` 时等待最长 180s 并返回精简结构化结论（`verdict: PASS / CHANGES_REQUESTED / NEEDS_DECISION`、`findings`、`fix_prompt`、`conflicts`），自动向已关联云效工单写审查评论。
  - `mesh_create_mr(repo_path, target_branch, title, description)`：审查 `PASS` 且无冲突后向云效开发分支创建合并请求（自动关联工单），**创建后暂停，绝不自动合并**。
  - `mesh_status` / `mesh_check_conflicts` / `mesh_resolve_conflict` / `mesh_trigger_autofix`
  - `mesh_create_issue`（仅用户明确要求建单时使用）/ `mesh_update_issue_stage` / `mesh_unlink_issue`

标准团队协同流程：
1. 默认**不自动建单**，复用仓库已绑定的云效工单；
2. 提交 commit / WIP 后调用 `mesh_review_local(..., wait=true)`；
3. 若返回 `CHANGES_REQUESTED`，把 `findings` 与 `fix_prompt` 返回给用户转交对应开发 Agent 修复，修完提交后复审；
4. 若返回 `PASS` 且无跨人冲突，调用 `mesh_create_mr` 向开发分支提 MR 后暂停等待人工合并。

## 3. 手动触发自检与全员碰撞

```bash
# 触发当前仓库或全部监听仓库的自检 + 全员冲突广播
mesh-bot trigger /path/to/repo

# 或通过本机控制 API 触发
curl -sS -X POST http://127.0.0.1:19820/api/v1/trigger/check-all
```

## 3. 组网与启动命令

```bash
# 1) 队长机：内嵌启动 Hub + MyGo 顶部状态栏
mesh-bot app --name Alice --embed-hub --repo /path/to/repo

# 2) 队友机（局域网直连）
mesh-bot app --name Bob --hub http://<Hub内网IP>:19810 --repo /path/to/repo

# 3) 队友机（通过 SSH 端口转发跨网段接入）
ssh -fNT -L 19810:127.0.0.1:19810 user@<Hub主机>
mesh-bot app --name Bob --hub http://127.0.0.1:19810 --repo /path/to/repo

# 4) 无界面模式（适合远程 SSH 开发机或内网服务器）
mesh-bot hub --listen :19810
mesh-bot daemon --name Charlie --hub http://<Hub内网IP>:19810 --repo /path/to/repo
```

## 4. 按项目精准监听与处理配置（`~/.mesh-bot/config.json`）

MeshBot **不会扫描系统里的所有仓库**，只监听 `repos` 中显式加入且 `enabled: true` 的项目。每个项目既可在状态栏 **📁 监听项目** 里单独勾选启用/停用，也可在配置中按项目单独覆盖策略，或在项目根目录放 `.mesh-bot.json` 由团队共享过滤规则：

```json
{
  "repos": [
    {
      "path": "/path/to/project-a",
      "name": "project-a",
      "enabled": true,
      "auto_self_review": true,
      "auto_guard_check": true,
      "ignore_branch_prefixes": ["release/", "tmp/"]
    }
  ]
}
```

| 全局字段 | 默认值 | 说明 |
| :--- | :--- | :--- |
| `ai_cli` | `"auto"` | `auto` / `codex` / `claude` / `agy` / `pi` / `opencode` / `gemini` / `mock` / `disabled` 或 `custom_agents` 键名 |
| `fallback_agent` | `""` | 主 AI CLI 失败或超时时自动降级切换的备用 CLI |
| `review_model` | `""` | 可选模型覆盖（如 `gpt-6.2-sol`） |
| `reasoning_effort` | `"medium"` | 推理强度：`low` / `medium` / `high` |
| `ai_bins` | `{}` | 显式指定 CLI 二进制绝对路径（如 `{"codex": "/path/to/codex"}`） |
| `custom_agents` | `{}` | 自定义 CLI 模板：`{"mybot": {"command": "...", "args": [...], "use_stdin": true}}` |
| `auto_self_review` | `true` | 本地变更是否自动触发单人自检 |
| `auto_guard_check` | `true` | 收到队友广播是否自动触发护盘冲突检测 |
| `auto_semantic_check` | `true` | 是否启用 L2 AI 语义冲突检测（关闭时仅跑零 AI 消耗的 L1 文本预检） |
| `enable_wip_watch` | `true` | 是否监听未提交 WIP 改动 |
| `wip_debounce_seconds` | `15` | WIP 连续编辑防抖秒数，避免频繁刷 AI |
| `ignore_branch_prefixes` | `["dependabot/", "renovate/"]` | 忽略的分支前缀 |
| `ignore_file_globs` | `["*.lock", "go.sum", ...]` | 纯命中这些模式时不触发评审 |
| `feishu_webhook` | `{enabled: false, notify_conflicts: true, notify_needs_decision: true}` | 飞书群 Webhook（Hub 端统一去重发送）：**仅推送多人协调事件**（跨人冲突 + `needs_decision`），单人自检只留在本机状态栏 |
| `concurrency` / `ai_timeout_sec` / `max_diff_chars` | `3` / `240` / `60000` | 并发上限、单次 AI 超时、Diff 最大字符数 |

## 5. 常见排查

- **两人没互相触发冲突检测**：运行 `mesh-bot status` 确认双方在同一个仓库上的 `repo_id` 一致（默认由 `origin` remote URL 归一化生成；无 remote 时取根 commit hash）。
- **状态栏模式找不到 `codex` / `claude`**：MeshBot 会自动扫描 `~/.nvm/versions/node/*/bin`、`~/.local/bin`、`/opt/homebrew/bin`；如路径特殊，在 `~/.mesh-bot/config.json` 的 `ai_bins` 中指定绝对路径。
- **不想消耗 AI 额度只想测文本合并冲突**：在状态栏 **⚙️ 处理策略** 中关闭 `auto_self_review` 和 `auto_semantic_check`，仅保留 `auto_guard_check`。
