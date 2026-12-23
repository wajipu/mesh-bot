package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// KoklamImportResult summarizes what was imported from ~/.koklam-pr-bot/config.json.
type KoklamImportResult struct {
	SourcePath    string
	AIProvider    string
	ReviewModel   string
	Effort        string
	ImportedBins  []string
	ImportedRepos []string
}

type koklamBotConfig struct {
	LocalRepoMap    map[string]string `json:"local_repo_map"`
	ReviewAgent     string            `json:"review_agent"`
	ReviewModel     string            `json:"review_model"`
	ReasoningEffort string            `json:"reasoning_effort"`
	TimeoutSeconds  int               `json:"timeout_seconds"`
	MaxDiffChars    int               `json:"max_diff_chars"`
	Concurrency     int               `json:"concurrency"`
	CodexBin        string            `json:"codex_bin"`
	ClaudeBin       string            `json:"claude_bin"`
	AgyBin          string            `json:"agy_bin"`
	PiBin           string            `json:"pi_bin"`
	OpencodeBin     string            `json:"opencode_bin"`
}

// DefaultKoklamConfigPath returns ~/.koklam-pr-bot/config.json.
func DefaultKoklamConfigPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".koklam-pr-bot", "config.json")
}

// ImportFromKoklamBot reads AI CLI settings, model/effort, binary paths, and optionally
// local_repo_map from ~/.koklam-pr-bot/config.json into cfg without modifying koklam-pr-bot.
func ImportFromKoklamBot(cfg *Config, sourcePath string, includeRepos bool) (*KoklamImportResult, error) {
	if sourcePath == "" {
		sourcePath = DefaultKoklamConfigPath()
	}
	data, err := os.ReadFile(sourcePath)
	if err != nil {
		return nil, fmt.Errorf("未找到 koklam-pr-bot 配置文件 (%s): %w", sourcePath, err)
	}
	var src koklamBotConfig
	if err := json.Unmarshal(data, &src); err != nil {
		return nil, fmt.Errorf("解析 koklam-pr-bot 配置失败: %w", err)
	}

	res := &KoklamImportResult{SourcePath: sourcePath}

	if strings.TrimSpace(src.ReviewAgent) != "" {
		cfg.AICLI = strings.TrimSpace(src.ReviewAgent)
		res.AIProvider = cfg.AICLI
	}
	if strings.TrimSpace(src.ReviewModel) != "" {
		cfg.ReviewModel = strings.TrimSpace(src.ReviewModel)
		res.ReviewModel = cfg.ReviewModel
	}
	if strings.TrimSpace(src.ReasoningEffort) != "" {
		cfg.ReasoningEffort = strings.TrimSpace(src.ReasoningEffort)
		res.Effort = cfg.ReasoningEffort
	}
	if src.TimeoutSeconds > 0 {
		cfg.AITimeoutSec = src.TimeoutSeconds
	}
	if src.MaxDiffChars > 0 {
		cfg.MaxDiffChars = src.MaxDiffChars
	}
	if src.Concurrency > 0 {
		cfg.Concurrency = src.Concurrency
	}

	if cfg.AIBins == nil {
		cfg.AIBins = map[string]string{}
	}
	bins := map[string]string{
		"codex":    src.CodexBin,
		"claude":   src.ClaudeBin,
		"agy":      src.AgyBin,
		"pi":       src.PiBin,
		"opencode": src.OpencodeBin,
	}
	for k, v := range bins {
		v = strings.TrimSpace(v)
		if v != "" {
			cfg.AIBins[k] = v
			res.ImportedBins = append(res.ImportedBins, k)
		}
	}
	sort.Strings(res.ImportedBins)

	if includeRepos && len(src.LocalRepoMap) > 0 {
		existing := make(map[string]bool, len(cfg.Repos))
		for _, r := range cfg.Repos {
			existing[r.Path] = true
		}
		keys := make([]string, 0, len(src.LocalRepoMap))
		for k := range src.LocalRepoMap {
			keys = append(keys, k)
		}
		sort.Strings(keys)

		for _, repoKey := range keys {
			p := strings.TrimSpace(src.LocalRepoMap[repoKey])
			if p == "" {
				continue
			}
			absPath, err := filepath.Abs(p)
			if err != nil {
				continue
			}
			if st, err := os.Stat(filepath.Join(absPath, ".git")); err != nil || (!st.IsDir() && !st.Mode().IsRegular()) {
				continue
			}
			if existing[absPath] {
				continue
			}
			existing[absPath] = true
			name := filepath.Base(absPath)
			if parts := strings.Split(repoKey, "/"); len(parts) > 0 && parts[len(parts)-1] != "" {
				name = parts[len(parts)-1]
			}
			cfg.Repos = append(cfg.Repos, RepoConfig{
				Path: absPath,
				Name: name,
			})
			res.ImportedRepos = append(res.ImportedRepos, name)
		}
	}

	return res, nil
}
