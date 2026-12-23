package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/user"
	"path/filepath"
	"strings"

	"mesh-bot/internal/notify"
	"mesh-bot/internal/yunxiao"
)

// RepoConfig represents a specific local git repository explicitly opted in for monitoring.
// Optional pointer fields override the global policy for this project only.
type RepoConfig struct {
	Path                 string   `json:"path"`
	RepoID               string   `json:"repo_id,omitempty"` // Auto-derived if empty
	Name                 string   `json:"name,omitempty"`    // Auto-derived from dir name if empty
	YunxiaoRepoID        int64    `json:"yunxiao_repo_id,omitempty"`
	YunxiaoWebURL        string   `json:"yunxiao_web_url,omitempty"`
	LinkedIssueID        string   `json:"linked_issue_id,omitempty"`
	LinkedIssueKey       string   `json:"linked_issue_key,omitempty"`
	LinkedIssueSubject   string   `json:"linked_issue_subject,omitempty"`
	LinkedIssueURL       string   `json:"linked_issue_url,omitempty"`
	LinkedIssueAssignee  string   `json:"linked_issue_assignee,omitempty"`
	LinkedIssueStatus    string   `json:"linked_issue_status,omitempty"`
	LinkedIssueType      string   `json:"linked_issue_type,omitempty"`
	LinkedIssueTypeID    string   `json:"linked_issue_type_id,omitempty"`
	Enabled              *bool    `json:"enabled,omitempty"` // nil means true
	AutoSelfReview       *bool    `json:"auto_self_review,omitempty"`
	AutoGuardCheck       *bool    `json:"auto_guard_check,omitempty"`
	AutoSemanticCheck    *bool    `json:"auto_semantic_check,omitempty"`
	EnableWIPWatch       *bool    `json:"enable_wip_watch,omitempty"`
	IgnoreBranchPrefixes []string `json:"ignore_branch_prefixes,omitempty"`
	IgnoreFileGlobs      []string `json:"ignore_file_globs,omitempty"`
}

// IsEnabled reports whether this repo is actively monitored (defaults to true).
func (r RepoConfig) IsEnabled() bool {
	if r.Enabled == nil {
		return true
	}
	return *r.Enabled
}

// WebURL returns the Yunxiao (or Git host) browser URL for this repository, if known.
func (r RepoConfig) WebURL() string {
	if strings.TrimSpace(r.YunxiaoWebURL) != "" {
		return strings.TrimSpace(r.YunxiaoWebURL)
	}
	if strings.HasPrefix(r.RepoID, "codeup.aliyun.com/") || strings.HasPrefix(r.RepoID, "github.com/") {
		return "https://" + r.RepoID
	}
	return ""
}

// ProjectFileConfig is an optional repo-root `.mesh-bot.json` shared by the team.
type ProjectFileConfig struct {
	RepoID               string   `json:"repo_id,omitempty"`
	Name                 string   `json:"name,omitempty"`
	IgnoreBranchPrefixes []string `json:"ignore_branch_prefixes,omitempty"`
	IgnoreFileGlobs      []string `json:"ignore_file_globs,omitempty"`
}

// LoadProjectFileConfig loads optional `<repoPath>/.mesh-bot.json` if present.
func LoadProjectFileConfig(repoPath string) *ProjectFileConfig {
	data, err := os.ReadFile(filepath.Join(repoPath, ".mesh-bot.json"))
	if err != nil {
		return nil
	}
	var pc ProjectFileConfig
	if err := json.Unmarshal(data, &pc); err != nil {
		return nil
	}
	return &pc
}

// BoolPtr returns a pointer to b.
func BoolPtr(b bool) *bool { return &b }

// CustomAgentConfig allows plugging any custom local CLI/script as a review or conflict agent.
type CustomAgentConfig struct {
	Command  string   `json:"command"`
	Args     []string `json:"args,omitempty"`
	UseStdin bool     `json:"use_stdin"`
}

// Config is the persistent per-developer configuration stored at ~/.mesh-bot/config.json.
type Config struct {
	PeerID        string `json:"peer_id"`
	DisplayName   string `json:"display_name"`
	HubURL        string `json:"hub_url"`
	EmbedHub      bool   `json:"embed_hub"`
	HubListenAddr string `json:"hub_listen_addr"`
	LocalAPIAddr  string `json:"local_api_addr"`

	// AI execution & fallback settings (aligned with koklam-pr-bot)
	AICLI           string                       `json:"ai_cli"`                   // auto, codex, claude, agy, pi, opencode, gemini, mock, disabled, or custom_agents key
	FallbackAgent   string                       `json:"fallback_agent,omitempty"` // optional backup CLI if primary fails/times out
	ReviewModel     string                       `json:"review_model"`             // optional model override
	ReasoningEffort string                       `json:"reasoning_effort"`         // low, medium, high
	AIBins          map[string]string            `json:"ai_bins,omitempty"`
	CustomAgents    map[string]CustomAgentConfig `json:"custom_agents,omitempty"`
	AITimeoutSec    int                          `json:"ai_timeout_sec"`
	MaxDiffChars    int                          `json:"max_diff_chars"`
	Concurrency     int                          `json:"concurrency"`

	// Processing & noise-control policies
	Paused               bool     `json:"paused"`
	AutoSelfReview       bool     `json:"auto_self_review"`
	AutoFix              bool     `json:"auto_fix"`
	MaxFixRounds         int      `json:"max_fix_rounds"`
	AutoGuardCheck       bool     `json:"auto_guard_check"`
	AutoSemanticCheck    bool     `json:"auto_semantic_check"`
	EnableWIPWatch       bool     `json:"enable_wip_watch"`
	WIPDebounceSec       int      `json:"wip_debounce_seconds"`
	PollIntervalSec      int      `json:"poll_interval_sec"`
	IgnoreBranchPrefixes []string            `json:"ignore_branch_prefixes,omitempty"`
	IgnoreFileGlobs      []string            `json:"ignore_file_globs,omitempty"`
	Feishu               notify.FeishuConfig `json:"feishu_webhook"`
	Yunxiao              yunxiao.Config      `json:"yunxiao"`

	Repos []RepoConfig `json:"repos"`
}

// DefaultPath returns ~/.mesh-bot/config.json.
func DefaultPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ".mesh-bot-config.json"
	}
	return filepath.Join(home, ".mesh-bot", "config.json")
}

// Default returns sensible defaults with battle-tested processing policies.
func Default() *Config {
	name := "dev"
	if u, err := user.Current(); err == nil && u.Username != "" {
		name = u.Username
	}
	return &Config{
		PeerID:               newID("peer"),
		DisplayName:          name,
		HubURL:               "http://127.0.0.1:19810",
		EmbedHub:             false,
		HubListenAddr:        ":19810",
		LocalAPIAddr:         "127.0.0.1:19820",
		AICLI:                "auto",
		FallbackAgent:        "",
		ReviewModel:          "",
		ReasoningEffort:      "medium",
		AIBins:               map[string]string{},
		CustomAgents:         map[string]CustomAgentConfig{},
		AITimeoutSec:         240,
		MaxDiffChars:         60000,
		Concurrency:          3,
		Paused:               false,
		AutoSelfReview:       true,
		AutoFix:              false,
		MaxFixRounds:         3,
		AutoGuardCheck:       true,
		AutoSemanticCheck:    true,
		EnableWIPWatch:       true,
		WIPDebounceSec:       15,
		PollIntervalSec:      5,
		IgnoreBranchPrefixes: []string{"dependabot/", "renovate/"},
		IgnoreFileGlobs:      []string{"*.lock", "package-lock.json", "yarn.lock", "pnpm-lock.yaml", "go.sum", "*.min.js"},
		Feishu:               notify.DefaultFeishuConfig(),
		Yunxiao:              yunxiao.DefaultConfig(),
		Repos:                []RepoConfig{},
	}
}

// Load reads config from path, creating a default one if it does not exist.
func Load(path string) (*Config, error) {
	if path == "" {
		path = DefaultPath()
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			cfg := Default()
			_ = Save(path, cfg)
			return cfg, nil
		}
		return nil, err
	}
	cfg := Default()
	if err := json.Unmarshal(data, cfg); err != nil {
		return nil, err
	}
	if cfg.PeerID == "" {
		cfg.PeerID = newID("peer")
	}
	if cfg.LocalAPIAddr == "" {
		cfg.LocalAPIAddr = "127.0.0.1:19820"
	}
	if cfg.HubListenAddr == "" {
		cfg.HubListenAddr = ":19810"
	}
	if cfg.AITimeoutSec <= 0 {
		cfg.AITimeoutSec = 240
	}
	if cfg.MaxDiffChars <= 0 {
		cfg.MaxDiffChars = 60000
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 3
	}
	if cfg.PollIntervalSec <= 0 {
		cfg.PollIntervalSec = 5
	}
	if cfg.WIPDebounceSec < 0 {
		cfg.WIPDebounceSec = 0
	}
	if cfg.MaxFixRounds <= 0 {
		cfg.MaxFixRounds = 3
	}
	if cfg.AIBins == nil {
		cfg.AIBins = map[string]string{}
	}
	if cfg.CustomAgents == nil {
		cfg.CustomAgents = map[string]CustomAgentConfig{}
	}
	if len(cfg.Yunxiao.ScanRoots) == 0 {
		cfg.Yunxiao.ScanRoots = yunxiao.DefaultConfig().ScanRoots
	}
	return cfg, nil
}

// Save writes config to path.
func Save(path string, cfg *Config) error {
	if path == "" {
		path = DefaultPath()
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

func newID(prefix string) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return prefix + "-" + hex.EncodeToString(b)
}
