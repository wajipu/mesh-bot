#!/usr/bin/env bash
set -euo pipefail

# 单机 A/B 双人实时联调演示脚本（不污染 ~/.mesh-bot/config.json）
# 用法:
#   ./scripts/ab-demo.sh                # 默认使用 mock AI（毫秒级出结果，零额度消耗）
#   ./scripts/ab-demo.sh --ai codex     # 使用真实本机 codex CLI 跑完整 AI 评审与语义分析
#   ./scripts/ab-demo.sh --ai claude    # 使用真实本机 claude CLI

ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
AI_CLI="mock"
HUB_PORT="19810"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --ai)
      AI_CLI="$2"
      shift 2
      ;;
    --port)
      HUB_PORT="$2"
      shift 2
      ;;
    *)
      echo "未知参数: $1"
      exit 1
      ;;
  esac
done

BIN="${ROOT_DIR}/bin/mesh-bot"
if [[ ! -x "${BIN}" ]]; then
  echo "正在编译 mesh-bot..."
  (cd "${ROOT_DIR}" && go build -o "${BIN}" ./cmd/mesh-bot)
fi

DEMO_DIR="/tmp/mesh-bot-ab-demo"
rm -rf "${DEMO_DIR}"
mkdir -p "${DEMO_DIR}"

ORIGIN="${DEMO_DIR}/origin.git"
SEED="${DEMO_DIR}/seed"
ALICE_REPO="${DEMO_DIR}/alice-repo"
BOB_REPO="${DEMO_DIR}/bob-repo"
ALICE_CFG="${DEMO_DIR}/alice-config.json"
BOB_CFG="${DEMO_DIR}/bob-config.json"

git_quiet() {
  local dir="$1"; shift
  GIT_AUTHOR_NAME="Demo" GIT_AUTHOR_EMAIL="demo@local" \
  GIT_COMMITTER_NAME="Demo" GIT_COMMITTER_EMAIL="demo@local" \
  git -C "${dir}" "$@" >/dev/null 2>&1
}

echo "1) 创建隔离演示仓库 (origin + alice-repo + bob-repo)..."
git init --bare -b main "${ORIGIN}" >/dev/null 2>&1
git clone "${ORIGIN}" "${SEED}" >/dev/null 2>&1
git_quiet "${SEED}" checkout -b main

cat > "${SEED}/service.go" <<'EOF'
package demo

func Greet() string {
	return "hello"
}
EOF

cat > "${SEED}/pricing.go" <<'EOF'
package demo

func CalculatePrice(amount int) int {
	return amount * 2
}
EOF

git_quiet "${SEED}" add .
git_quiet "${SEED}" commit -m "init demo repo"
git_quiet "${SEED}" push -u origin main

git clone "${ORIGIN}" "${ALICE_REPO}" >/dev/null 2>&1
git clone "${ORIGIN}" "${BOB_REPO}" >/dev/null 2>&1

cat > "${ALICE_CFG}" <<EOF
{
  "peer_id": "demo-alice",
  "display_name": "Alice",
  "hub_url": "http://127.0.0.1:${HUB_PORT}",
  "embed_hub": true,
  "hub_listen_addr": "127.0.0.1:${HUB_PORT}",
  "local_api_addr": "127.0.0.1:19820",
  "ai_cli": "${AI_CLI}",
  "ai_timeout_sec": 120,
  "auto_self_review": true,
  "auto_guard_check": true,
  "auto_semantic_check": true,
  "enable_wip_watch": false,
  "poll_interval_sec": 5,
  "repos": []
}
EOF

cat > "${BOB_CFG}" <<EOF
{
  "peer_id": "demo-bob",
  "display_name": "Bob",
  "hub_url": "http://127.0.0.1:${HUB_PORT}",
  "embed_hub": false,
  "local_api_addr": "127.0.0.1:19821",
  "ai_cli": "${AI_CLI}",
  "ai_timeout_sec": 120,
  "auto_self_review": true,
  "auto_guard_check": true,
  "auto_semantic_check": true,
  "enable_wip_watch": false,
  "poll_interval_sec": 5,
  "repos": []
}
EOF

PIDS=()
cleanup() {
  echo ""
  echo "正在清理演示进程..."
  for pid in "${PIDS[@]:-}"; do
    kill "${pid}" >/dev/null 2>&1 || true
  done
}
trap cleanup EXIT

echo "2) 启动 Alice（MyGo 顶部状态栏 + 内嵌 Hub :${HUB_PORT}，AI=${AI_CLI}）..."
"${BIN}" app --config "${ALICE_CFG}" --repo "${ALICE_REPO}" >"${DEMO_DIR}/alice.log" 2>&1 &
PIDS+=($!)

for _ in $(seq 1 30); do
  if curl -sS "http://127.0.0.1:${HUB_PORT}/health" >/dev/null 2>&1; then
    break
  fi
  sleep 0.3
done

echo "3) 启动 Bob（后台守护 Bot，连接到 Alice 的 Hub）..."
"${BIN}" daemon --config "${BOB_CFG}" --repo "${BOB_REPO}" >"${DEMO_DIR}/bob.log" 2>&1 &
PIDS+=($!)
sleep 2

echo ""
echo ">>> 现在看你的 macOS 顶部状态栏，应该已经出现「🟢 2人在线」（Alice + Bob）！"
read -r -p "按回车开始【场景 1：L1 文本冲突（Alice 本地 commit vs Bob 未提交 WIP）】..."

cat > "${BOB_REPO}/service.go" <<'EOF'
package demo

func Greet() string {
	return "hello from Bob (uncommitted WIP)"
}
EOF

git_quiet "${ALICE_REPO}" checkout -b feat/alice-greet
cat > "${ALICE_REPO}/service.go" <<'EOF'
package demo

// TODO: support i18n
func Greet() string {
	return "hello from Alice"
}
EOF
git_quiet "${ALICE_REPO}" add service.go
git_quiet "${ALICE_REPO}" commit -m "alice updates greeting"

curl -sS -X POST "http://127.0.0.1:19820/api/v1/trigger/commit" \
  -H 'Content-Type: application/json' \
  -d "{\"repo_path\":\"${ALICE_REPO}\"}" >/dev/null

echo "已触发！等待 2 秒后看顶部状态栏（应变为 ⚠️ 1冲突 · 2人，点开可看 service.go 冲突与自检建议）..."
sleep 2

echo ""
read -r -p "按回车开始【场景 2：L2 跨文件语义冲突（无文本冲突，但 Alice 改了 Bob 调用的函数名）】..."

git_quiet "${BOB_REPO}" checkout -- service.go
cat > "${BOB_REPO}/handler.go" <<'EOF'
package demo

func HandleOrder() int {
	return CalculatePrice(100)
}
EOF
git_quiet "${BOB_REPO}" add handler.go
git_quiet "${BOB_REPO}" commit -m "bob calls CalculatePrice"

git_quiet "${ALICE_REPO}" checkout main
git_quiet "${ALICE_REPO}" checkout -b feat/alice-rename-price
cat > "${ALICE_REPO}/pricing.go" <<'EOF'
package demo

func CalculateDiscountedPrice(amount int, rate float64) int {
	return int(float64(amount) * rate)
}
EOF
git_quiet "${ALICE_REPO}" add pricing.go
git_quiet "${ALICE_REPO}" commit -m "alice renames CalculatePrice"

curl -sS -X POST "http://127.0.0.1:19820/api/v1/trigger/commit" \
  -H 'Content-Type: application/json' \
  -d "{\"repo_path\":\"${ALICE_REPO}\"}" >/dev/null

echo "已触发！点开顶部状态栏 → ⚡ 跨人冲突雷达 → Alice ↔ Bob，可看到「语义冲突」详情并一键复制修复指令。"
echo ""
read -r -p "演示完成，按回车退出并自动清理临时进程..."
