#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
SRC_DIR="${ROOT_DIR}/skills/mesh-bot"

TARGETS=(
  "${HOME}/.agents/skills/mesh-bot"
  "${HOME}/.gemini/skills/mesh-bot"
)

if [ -d "${HOME}/.claude" ]; then
  TARGETS+=("${HOME}/.claude/skills/mesh-bot")
fi

for dst in "${TARGETS[@]}"; do
  mkdir -p "$(dirname "${dst}")"
  rm -rf "${dst}"
  ln -s "${SRC_DIR}" "${dst}"
  echo "Linked skill -> ${dst}"
done

echo "Done! MeshBot skill is now available to your local AI agents."
