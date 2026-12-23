package updater

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Build-time metadata injected via -ldflags in scripts/build-app.sh.
var (
	Version        = "0.1.0"
	CommitSHA      = "dev"
	DefaultRepoDir = ""
	GitHubRepo     = "wajipu/mesh-bot"
)

// CheckResult describes the outcome of checking for a newer version.
type CheckResult struct {
	CurrentVersion string
	CurrentCommit  string
	LatestCommit   string
	BehindCount    int
	HasUpdate      bool
	Summary        string
	RepoDir        string
	Mode           string // "git" or "release"
}

// ResolveRepoDir locates the local mesh-bot git repository if available.
func ResolveRepoDir() string {
	candidates := []string{}
	if DefaultRepoDir != "" {
		candidates = append(candidates, DefaultRepoDir)
	}
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		// e.g. <repo>/dist/MeshBot.app/Contents/MacOS/mesh-bot -> <repo>
		candidates = append(candidates,
			filepath.Clean(filepath.Join(exeDir, "..", "..", "..", "..")),
			filepath.Clean(filepath.Join(exeDir, "..")),
		)
	}
	if cwd, err := os.Getwd(); err == nil {
		candidates = append(candidates, cwd)
	}
	for _, dir := range candidates {
		if st, err := os.Stat(filepath.Join(dir, ".git")); err == nil && (st.IsDir() || st.Mode().IsRegular()) {
			if _, err := os.Stat(filepath.Join(dir, "cmd", "mesh-bot", "main.go")); err == nil {
				return dir
			}
		}
	}
	return ""
}

// CurrentLabel returns a concise version display string.
func CurrentLabel() string {
	sha := CommitSHA
	if sha == "" || sha == "dev" {
		if dir := ResolveRepoDir(); dir != "" {
			if out, err := runCmd(context.Background(), dir, "git", "rev-parse", "--short", "HEAD"); err == nil && strings.TrimSpace(out) != "" {
				sha = strings.TrimSpace(out)
			}
		}
	}
	return fmt.Sprintf("v%s (%s)", Version, sha)
}

// Check queries origin/main (in local git repo) or GitHub Releases for newer updates.
func Check(ctx context.Context) (*CheckResult, error) {
	if repoDir := ResolveRepoDir(); repoDir != "" {
		return checkGit(ctx, repoDir)
	}
	return checkGitHubRelease(ctx)
}

func checkGit(ctx context.Context, repoDir string) (*CheckResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	if _, err := runCmd(ctx, repoDir, "git", "fetch", "origin", "main", "--quiet"); err != nil {
		return nil, fmt.Errorf("拉取远端信息失败: %w", err)
	}

	curSHA, _ := runCmd(ctx, repoDir, "git", "rev-parse", "--short", "HEAD")
	curSHA = strings.TrimSpace(curSHA)
	if CommitSHA != "" && CommitSHA != "dev" {
		curSHA = CommitSHA
	}

	latestSHA, err := runCmd(ctx, repoDir, "git", "rev-parse", "--short", "origin/main")
	if err != nil {
		return nil, err
	}
	latestSHA = strings.TrimSpace(latestSHA)

	behindStr, err := runCmd(ctx, repoDir, "git", "rev-list", "--count", curSHA+"..origin/main")
	if err != nil {
		behindStr, _ = runCmd(ctx, repoDir, "git", "rev-list", "--count", "HEAD..origin/main")
	}
	behind, _ := strconv.Atoi(strings.TrimSpace(behindStr))

	subject, _ := runCmd(ctx, repoDir, "git", "log", "-1", "--pretty=%s", "origin/main")
	subject = strings.TrimSpace(subject)

	res := &CheckResult{
		CurrentVersion: Version,
		CurrentCommit:  curSHA,
		LatestCommit:   latestSHA,
		BehindCount:    behind,
		HasUpdate:      behind > 0 || (curSHA != "" && latestSHA != "" && curSHA != latestSHA),
		RepoDir:        repoDir,
		Mode:           "git",
	}
	if res.HasUpdate {
		res.Summary = fmt.Sprintf("发现新版本 %s（领先 %d 个提交：%s）", latestSHA, maxInt(behind, 1), subject)
	} else {
		res.Summary = fmt.Sprintf("已是最新版本 (%s)", curSHA)
	}
	return res, nil
}

func checkGitHubRelease(ctx context.Context) (*CheckResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	ghPath, err := exec.LookPath("gh")
	if err != nil {
		return &CheckResult{
			CurrentVersion: Version,
			CurrentCommit:  CommitSHA,
			HasUpdate:      false,
			Summary:        "未检测到本地 Git 仓库，请通过 GitHub 拉取最新代码更新",
			Mode:           "release",
		}, nil
	}

	out, err := runCmd(ctx, "", ghPath, "api", "repos/"+GitHubRepo+"/commits/main")
	if err != nil {
		return nil, fmt.Errorf("查询 GitHub 失败: %w", err)
	}
	var payload struct {
		SHA    string `json:"sha"`
		Commit struct {
			Message string `json:"message"`
		} `json:"commit"`
	}
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		return nil, err
	}
	short := payload.SHA
	if len(short) > 7 {
		short = short[:7]
	}
	hasUpdate := CommitSHA != "" && CommitSHA != "dev" && short != "" && short != CommitSHA
	summary := fmt.Sprintf("已是最新版本 (%s)", short)
	if hasUpdate {
		firstLine := strings.Split(payload.Commit.Message, "\n")[0]
		summary = fmt.Sprintf("GitHub 有新提交 %s：%s", short, firstLine)
	}
	return &CheckResult{
		CurrentVersion: Version,
		CurrentCommit:  CommitSHA,
		LatestCommit:   short,
		HasUpdate:      hasUpdate,
		Summary:        summary,
		Mode:           "release",
	}, nil
}

// ApplyAndScheduleRestart pulls latest main, rebuilds MeshBot.app, and schedules a detached relaunch.
// Caller should quit the current app immediately after receiving nil error.
func ApplyAndScheduleRestart(ctx context.Context) error {
	repoDir := ResolveRepoDir()
	if repoDir == "" {
		return fmt.Errorf("未找到本地 mesh-bot 源码仓库，无法自动重新编译；请手动 git pull 后运行 ./scripts/build-app.sh")
	}

	buildCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	if _, err := runCmd(buildCtx, repoDir, "git", "pull", "--ff-only", "origin", "main"); err != nil {
		return fmt.Errorf("git pull 失败（请检查是否有未提交修改）: %w", err)
	}

	buildScript := filepath.Join(repoDir, "scripts", "build-app.sh")
	if _, err := runCmd(buildCtx, repoDir, "bash", buildScript); err != nil {
		return fmt.Errorf("重新编译 MeshBot.app 失败: %w", err)
	}

	appBundle := filepath.Join(repoDir, "dist", "MeshBot.app")
	// Spawn a detached relauncher that waits for current process to exit, then opens the rebuilt app
	relaunch := exec.Command("sh", "-c", fmt.Sprintf("sleep 1.2 && open -n %q", appBundle))
	if err := relaunch.Start(); err != nil {
		return fmt.Errorf("拉起新版失败: %w", err)
	}
	return nil
}

func runCmd(ctx context.Context, dir, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	// Ensure Homebrew / Go / git are in PATH even when launched from macOS GUI
	home, _ := os.UserHomeDir()
	extraPath := strings.Join([]string{
		"/opt/homebrew/bin",
		"/usr/local/bin",
		filepath.Join(home, "go", "bin"),
		"/usr/bin",
		"/bin",
		os.Getenv("PATH"),
	}, ":")
	cmd.Env = append(os.Environ(), "PATH="+extraPath)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%s %s: %w (%s)", name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
