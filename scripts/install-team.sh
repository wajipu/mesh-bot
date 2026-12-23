#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
APP_BIN="${ROOT_DIR}/dist/MeshBot.app/Contents/MacOS/mesh-bot"
RULE_FILE="${ROOT_DIR}/rules/MESH_BOT_RULE.md"

echo "=== 1/4 构建 MeshBot.app (pure Go + MyGo) ==="
if [ ! -x "${APP_BIN}" ]; then
  "${ROOT_DIR}/scripts/build-app.sh"
else
  echo "已检测到 ${APP_BIN}（如需重编请运行 ./scripts/build-app.sh）"
fi

echo "=== 2/4 安装 Agent Skill ==="
"${ROOT_DIR}/scripts/install-skill.sh"
if [ -d "${HOME}/.codex" ]; then
  mkdir -p "${HOME}/.codex/skills"
  rm -rf "${HOME}/.codex/skills/mesh-bot"
  ln -s "${ROOT_DIR}/skills/mesh-bot" "${HOME}/.codex/skills/mesh-bot"
  echo "Linked skill -> ${HOME}/.codex/skills/mesh-bot"
fi

echo "=== 3/4 注册 mesh-bot MCP Server (Antigravity / Claude Code / Codex) ==="
python3 - "${APP_BIN}" "${RULE_FILE}" << 'PYEOF'
import json, os, sys

app_bin = sys.argv[1]
rule_file = sys.argv[2]
with open(rule_file, "r", encoding="utf-8") as f:
    rule_body = f.read().strip()

# 1. Antigravity MCP config
agy_mcp = os.path.expanduser("~/.gemini/config/mcp_config.json")
if os.path.exists(os.path.dirname(agy_mcp)):
    data = {}
    if os.path.exists(agy_mcp):
        with open(agy_mcp, "r", encoding="utf-8") as f:
            data = json.load(f)
    data.setdefault("mcpServers", {})["mesh-bot"] = {
        "command": app_bin,
        "args": ["mcp"],
    }
    with open(agy_mcp, "w", encoding="utf-8") as f:
        json.dump(data, f, indent=2, ensure_ascii=False)
    print(f"Registered MCP -> {agy_mcp}")

# 2. Claude Code MCP config
claude_json = os.path.expanduser("~/.claude.json")
if os.path.exists(claude_json):
    with open(claude_json, "r", encoding="utf-8") as f:
        data = json.load(f)
    data.setdefault("mcpServers", {})["mesh-bot"] = {
        "type": "stdio",
        "command": app_bin,
        "args": ["mcp"],
        "env": {},
    }
    with open(claude_json, "w", encoding="utf-8") as f:
        json.dump(data, f, indent=2, ensure_ascii=False)
    print(f"Registered MCP -> {claude_json}")

# 3. Codex MCP config
codex_toml = os.path.expanduser("~/.codex/config.toml")
if os.path.exists(codex_toml):
    with open(codex_toml, "r", encoding="utf-8") as f:
        txt = f.read()
    if "[mcp_servers.mesh-bot]" not in txt:
        txt += f'\n[mcp_servers.mesh-bot]\ncommand = "{app_bin}"\nargs = ["mcp"]\n'
        with open(codex_toml, "w", encoding="utf-8") as f:
            f.write(txt)
        print(f"Registered MCP -> {codex_toml}")
    else:
        print(f"MCP already present -> {codex_toml}")

# 4. Install/update global workflow rules idempotently
HEADER = "## 内网多人协同自检与云效 MR 闭环（MeshBot MCP）"
OLD_HEADER = "## 内网多人协同自检与云效工单闭环（MeshBot MCP）"

def upsert_rule(path):
    if not os.path.exists(os.path.dirname(path)):
        return
    existing = ""
    if os.path.exists(path):
        with open(path, "r", encoding="utf-8") as f:
            existing = f.read()
    for h in (HEADER, OLD_HEADER):
        idx = existing.find(h)
        if idx != -1:
            # Replace from header to next top-level '## ' or EOF
            nxt = existing.find("\n## ", idx + len(h))
            if nxt == -1:
                updated = existing[:idx].rstrip() + "\n\n" + rule_body + "\n"
            else:
                updated = existing[:idx].rstrip() + "\n\n" + rule_body + "\n" + existing[nxt:]
            with open(path, "w", encoding="utf-8") as f:
                f.write(updated)
            print(f"Updated global rule -> {path}")
            return
    updated = (existing.rstrip() + "\n\n" + rule_body + "\n") if existing.strip() else (rule_body + "\n")
    with open(path, "w", encoding="utf-8") as f:
        f.write(updated)
    print(f"Installed global rule -> {path}")

upsert_rule(os.path.expanduser("~/.gemini/GEMINI.md"))
upsert_rule(os.path.expanduser("~/.codex/AGENTS.md"))

claude_md = os.path.expanduser("~/.claude/CLAUDE.md")
if os.path.exists(claude_md):
    with open(claude_md, "r", encoding="utf-8") as f:
        ct = f.read()
    if "AGENTS.md" not in ct:
        upsert_rule(claude_md)
    else:
        print(f"Claude Code inherits AGENTS.md -> {claude_md}")
PYEOF

echo "=== 4/4 探测内网 Hub ==="
"${APP_BIN}" discover || true
echo ""
echo "✅ 安装完成！请执行以下命令启动顶部状态栏："
echo "   open \"${ROOT_DIR}/dist/MeshBot.app\""
echo "   （新开 Agent 会话后，mesh-bot MCP 与全局协同规则会自动生效）"
