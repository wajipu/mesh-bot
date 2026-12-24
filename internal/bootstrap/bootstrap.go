package bootstrap

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	meshbot "mesh-bot"
)

const (
	ruleHeader    = "## 内网多人协同自检与云效 MR 闭环（MeshBot MCP）"
	oldRuleHeader = "## 内网多人协同自检与云效工单闭环（MeshBot MCP）"
)

// SyncResult summarizes what was synced on startup or manual refresh.
type SyncResult struct {
	SkillsUpdated int
	MCPUpdated    int
	RulesUpdated  int
	Errors        []string
}

// SyncAgentIntegrations idempotently installs or updates MeshBot's embedded Skill,
// MCP server registration, and global workflow rules for Antigravity, Claude Code, and Codex.
func SyncAgentIntegrations() SyncResult {
	var res SyncResult
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		res.Errors = append(res.Errors, "无法获取用户目录")
		return res
	}
	exe, err := os.Executable()
	if err != nil || exe == "" {
		res.Errors = append(res.Errors, "无法获取当前可执行文件路径")
		return res
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil && resolved != "" {
		exe = resolved
	}

	// 1. Sync embedded SKILL.md into installed agent skill directories
	skillDirs := []string{
		filepath.Join(home, ".agents", "skills", "mesh-bot"),
		filepath.Join(home, ".gemini", "skills", "mesh-bot"),
	}
	if dirExists(filepath.Join(home, ".claude")) {
		skillDirs = append(skillDirs, filepath.Join(home, ".claude", "skills", "mesh-bot"))
	}
	if dirExists(filepath.Join(home, ".codex")) {
		skillDirs = append(skillDirs, filepath.Join(home, ".codex", "skills", "mesh-bot"))
	}
	for _, dir := range skillDirs {
		if isSymlink(dir) {
			// Developer symlink pointing to local git clone; leave intact so repo edits stay live.
			continue
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("skill dir %s: %v", dir, err))
			continue
		}
		dst := filepath.Join(dir, "SKILL.md")
		existing, _ := os.ReadFile(dst)
		if string(existing) != meshbot.SkillMD {
			if err := os.WriteFile(dst, []byte(meshbot.SkillMD), 0o644); err != nil {
				res.Errors = append(res.Errors, fmt.Sprintf("write %s: %v", dst, err))
				continue
			}
			res.SkillsUpdated++
		}
	}

	// 2. Register/update MCP server in Antigravity, Claude Code, and Codex configs
	agyMCP := filepath.Join(home, ".gemini", "config", "mcp_config.json")
	if dirExists(filepath.Dir(agyMCP)) {
		if changed, err := upsertJSONMCP(agyMCP, exe, false); err != nil {
			res.Errors = append(res.Errors, "agy mcp: "+err.Error())
		} else if changed {
			res.MCPUpdated++
		}
	}

	claudeJSON := filepath.Join(home, ".claude.json")
	if fileExists(claudeJSON) {
		if changed, err := upsertJSONMCP(claudeJSON, exe, true); err != nil {
			res.Errors = append(res.Errors, "claude mcp: "+err.Error())
		} else if changed {
			res.MCPUpdated++
		}
	}

	codexTOML := filepath.Join(home, ".codex", "config.toml")
	if fileExists(codexTOML) {
		if changed, err := upsertCodexTOMLMCP(codexTOML, exe); err != nil {
			res.Errors = append(res.Errors, "codex mcp: "+err.Error())
		} else if changed {
			res.MCPUpdated++
		}
	}

	// 3b. Register lightweight PostToolUse inbox hook in Claude Code & Codex so running Agents
	// automatically receive live Feishu @mentions / teammate feedback matched to their PWD + git branch.
	claudeSettings := filepath.Join(home, ".claude", "settings.json")
	if fileExists(claudeSettings) {
		if changed, err := upsertPostToolUseHook(claudeSettings, exe); err != nil {
			res.Errors = append(res.Errors, "claude hook: "+err.Error())
		} else if changed {
			res.MCPUpdated++
		}
	}
	codexHooks := filepath.Join(home, ".codex", "hooks.json")
	if fileExists(codexHooks) {
		if changed, err := upsertPostToolUseHook(codexHooks, exe); err != nil {
			res.Errors = append(res.Errors, "codex hook: "+err.Error())
		} else if changed {
			res.MCPUpdated++
		}
	}

	// 4. Upsert global workflow rules idempotently
	ruleBody := strings.TrimSpace(meshbot.RuleMD)
	ruleTargets := []string{}
	if dirExists(filepath.Join(home, ".gemini")) {
		ruleTargets = append(ruleTargets, filepath.Join(home, ".gemini", "GEMINI.md"))
	}
	if dirExists(filepath.Join(home, ".codex")) {
		ruleTargets = append(ruleTargets, filepath.Join(home, ".codex", "AGENTS.md"))
	}
	claudeMD := filepath.Join(home, ".claude", "CLAUDE.md")
	if fileExists(claudeMD) {
		if raw, err := os.ReadFile(claudeMD); err == nil && !strings.Contains(string(raw), "AGENTS.md") {
			ruleTargets = append(ruleTargets, claudeMD)
		}
	} else if dirExists(filepath.Join(home, ".claude")) && !dirExists(filepath.Join(home, ".codex")) {
		ruleTargets = append(ruleTargets, claudeMD)
	}

	for _, target := range ruleTargets {
		if changed, err := upsertGlobalRule(target, ruleBody); err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("rule %s: %v", target, err))
		} else if changed {
			res.RulesUpdated++
		}
	}

	return res
}

func upsertJSONMCP(path, exe string, includeType bool) (bool, error) {
	data := make(map[string]any)
	if raw, err := os.ReadFile(path); err == nil && len(strings.TrimSpace(string(raw))) > 0 {
		if err := json.Unmarshal(raw, &data); err != nil {
			return false, err
		}
	}
	servers, ok := data["mcpServers"].(map[string]any)
	if !ok || servers == nil {
		servers = make(map[string]any)
		data["mcpServers"] = servers
	}

	if existing, ok := servers["mesh-bot"].(map[string]any); ok {
		if cmd, _ := existing["command"].(string); cmd == exe {
			return false, nil
		}
	}

	entry := map[string]any{
		"command": exe,
		"args":    []string{"mcp"},
	}
	if includeType {
		entry["type"] = "stdio"
		entry["env"] = map[string]any{}
	}
	servers["mesh-bot"] = entry

	out, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return false, err
	}
	return true, os.WriteFile(path, append(out, '\n'), 0o644)
}

func upsertCodexTOMLMCP(path, exe string) (bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	txt := string(raw)
	block := fmt.Sprintf("[mcp_servers.mesh-bot]\ncommand = %q\nargs = [\"mcp\"]\n", exe)

	if idx := strings.Index(txt, "[mcp_servers.mesh-bot]"); idx != -1 {
		end := strings.Index(txt[idx+1:], "\n[")
		var existingBlock string
		if end == -1 {
			existingBlock = strings.TrimSpace(txt[idx:])
		} else {
			existingBlock = strings.TrimSpace(txt[idx : idx+1+end])
		}
		if existingBlock == strings.TrimSpace(block) {
			return false, nil
		}
		var updated string
		if end == -1 {
			updated = strings.TrimRight(txt[:idx], "\n") + "\n\n" + block
		} else {
			updated = strings.TrimRight(txt[:idx], "\n") + "\n\n" + block + "\n" + strings.TrimLeft(txt[idx+1+end:], "\n")
		}
		return true, os.WriteFile(path, []byte(updated), 0o644)
	}

	updated := strings.TrimRight(txt, "\n") + "\n\n" + block
	return true, os.WriteFile(path, []byte(updated), 0o644)
}

func upsertGlobalRule(path, ruleBody string) (bool, error) {
	existing := ""
	if raw, err := os.ReadFile(path); err == nil {
		existing = string(raw)
	}
	for _, h := range []string{ruleHeader, oldRuleHeader} {
		if idx := strings.Index(existing, h); idx != -1 {
			nxt := strings.Index(existing[idx+len(h):], "\n## ")
			var updated string
			if nxt == -1 {
				updated = strings.TrimRight(existing[:idx], "\n") + "\n\n" + ruleBody + "\n"
			} else {
				updated = strings.TrimRight(existing[:idx], "\n") + "\n\n" + ruleBody + "\n" + existing[idx+len(h)+nxt:]
			}
			if updated == existing {
				return false, nil
			}
			return true, os.WriteFile(path, []byte(updated), 0o644)
		}
	}
	var updated string
	if strings.TrimSpace(existing) == "" {
		updated = ruleBody + "\n"
	} else {
		updated = strings.TrimRight(existing, "\n") + "\n\n" + ruleBody + "\n"
	}
	return true, os.WriteFile(path, []byte(updated), 0o644)
}

func dirExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func isSymlink(p string) bool {
	st, err := os.Lstat(p)
	return err == nil && st.Mode()&os.ModeSymlink != 0
}

// upsertPostToolUseHook idempotently registers `<exe> inbox --mark-read` under both
// `hooks.UserPromptSubmit` and `hooks.PostToolUse` in Claude Code (~/.claude/settings.json) and Codex (~/.codex/hooks.json).
func upsertPostToolUseHook(path, exe string) (bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return false, err
	}
	hooksMap, ok := root["hooks"].(map[string]any)
	if !ok {
		hooksMap = make(map[string]any)
		root["hooks"] = hooksMap
	}
	wantCmd := fmt.Sprintf("%q inbox --mark-read", exe)
	changedAny := false

	for _, eventName := range []string{"UserPromptSubmit", "PostToolUse"} {
		list, _ := hooksMap[eventName].([]any)
		found := false
		for i, item := range list {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			inner, _ := m["hooks"].([]any)
			for j, h := range inner {
				hm, ok := h.(map[string]any)
				if !ok {
					continue
				}
				cmdStr, _ := hm["command"].(string)
				if strings.Contains(cmdStr, "inbox --mark-read") && strings.Contains(cmdStr, "mesh-bot") {
					found = true
					if cmdStr != wantCmd {
						hm["command"] = wantCmd
						inner[j] = hm
						m["hooks"] = inner
						list[i] = m
						hooksMap[eventName] = list
						changedAny = true
					}
					break
				}
			}
			if found {
				break
			}
		}
		if !found {
			entry := map[string]any{
				"hooks": []any{
					map[string]any{
						"type":    "command",
						"command": wantCmd,
						"timeout": 3,
					},
				},
			}
			hooksMap[eventName] = append(list, entry)
			changedAny = true
		}
	}

	if !changedAny {
		return false, nil
	}
	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return false, err
	}
	return true, os.WriteFile(path, append(out, '\n'), 0o644)
}
