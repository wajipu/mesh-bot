package updater

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
	LatestVersion  string
	LatestCommit   string
	BehindCount    int
	HasUpdate      bool
	Summary        string
	RepoDir        string
	DownloadURL    string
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

	latestTag, _ := runCmd(ctx, repoDir, "git", "describe", "--tags", "--abbrev=0", "origin/main")
	latestTag = strings.TrimSpace(latestTag)
	latestLabel := latestSHA
	if latestTag != "" {
		latestLabel = fmt.Sprintf("%s (%s)", latestTag, latestSHA)
	}

	res := &CheckResult{
		CurrentVersion: Version,
		CurrentCommit:  curSHA,
		LatestVersion:  latestTag,
		LatestCommit:   latestLabel,
		BehindCount:    behind,
		HasUpdate:      behind > 0 || (curSHA != "" && latestSHA != "" && curSHA != latestSHA),
		RepoDir:        repoDir,
		Mode:           "git",
	}
	if res.HasUpdate {
		res.Summary = fmt.Sprintf("领先 %d 个提交：%s", maxInt(behind, 1), subject)
	} else {
		res.Summary = fmt.Sprintf("已是最新版本 (%s)", curSHA)
	}
	return res, nil
}

func checkGitHubRelease(ctx context.Context) (*CheckResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	apiURL := fmt.Sprintf("https://api.github.com/repos/%s/releases/latest", GitHubRepo)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "MeshBot/"+Version)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("检查 GitHub Release 失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return &CheckResult{
			CurrentVersion: Version,
			CurrentCommit:  CommitSHA,
			HasUpdate:      false,
			Summary:        "暂无已发布的 Release 版本",
			Mode:           "release",
		}, nil
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("GitHub Release API 返回 %d", resp.StatusCode)
	}

	var rel struct {
		TagName string `json:"tag_name"`
		Name    string `json:"name"`
		Assets  []struct {
			Name               string `json:"name"`
			BrowserDownloadURL string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return nil, err
	}

	wantAsset := fmt.Sprintf("MeshBot-darwin-%s.zip", runtime.GOARCH)
	dlURL := ""
	for _, a := range rel.Assets {
		if a.Name == wantAsset {
			dlURL = a.BrowserDownloadURL
			break
		}
	}

	curVer := strings.TrimPrefix(strings.TrimSpace(Version), "v")
	latestVer := strings.TrimPrefix(strings.TrimSpace(rel.TagName), "v")
	hasUpdate := latestVer != "" && latestVer != curVer

	summary := fmt.Sprintf("已是最新版本 (v%s)", curVer)
	if hasUpdate {
		summary = "点击右侧「立即更新」自动下载安装并重启"
	}
	return &CheckResult{
		CurrentVersion: Version,
		CurrentCommit:  CommitSHA,
		LatestVersion:  rel.TagName,
		LatestCommit:   rel.TagName,
		HasUpdate:      hasUpdate,
		Summary:        summary,
		DownloadURL:    dlURL,
		Mode:           "release",
	}, nil
}

// ApplyAndScheduleRestart updates MeshBot.app (either via local git rebuild or direct GitHub Release zip download)
// and schedules a detached relaunch. Caller should quit the current app immediately after receiving nil error.
func ApplyAndScheduleRestart(ctx context.Context) error {
	if repoDir := ResolveRepoDir(); repoDir != "" {
		return applyFromGit(ctx, repoDir)
	}
	return applyFromRelease(ctx)
}

func applyFromGit(ctx context.Context, repoDir string) error {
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
	pid := os.Getpid()
	script := fmt.Sprintf("for i in $(seq 1 25); do kill -0 %d 2>/dev/null || break; sleep 0.2; done; open %q", pid, appBundle)
	relaunch := exec.Command("sh", "-c", script)
	if err := relaunch.Start(); err != nil {
		return fmt.Errorf("拉起新版失败: %w", err)
	}
	return nil
}

func applyFromRelease(ctx context.Context) error {
	res, err := checkGitHubRelease(ctx)
	if err != nil {
		return err
	}
	if res.DownloadURL == "" {
		return fmt.Errorf("最新版本 %s 未找到 %s 安装包", res.LatestVersion, runtime.GOARCH)
	}

	// Locate current .app bundle (e.g. /Applications/MeshBot.app)
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	appBundle := ""
	cur := filepath.Dir(exe)
	for i := 0; i < 4; i++ {
		if strings.HasSuffix(cur, ".app") {
			appBundle = cur
			break
		}
		cur = filepath.Dir(cur)
	}
	if appBundle == "" {
		appBundle = "/Applications/MeshBot.app"
	}

	dlCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	tmpDir, err := os.MkdirTemp("", "meshbot-update-*")
	if err != nil {
		return err
	}
	zipPath := filepath.Join(tmpDir, "MeshBot.zip")

	req, err := http.NewRequestWithContext(dlCtx, http.MethodGet, res.DownloadURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "MeshBot/"+Version)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("下载更新包失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("下载更新包返回 HTTP %d", resp.StatusCode)
	}
	f, err := os.Create(zipPath)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		return fmt.Errorf("写入更新包失败: %w", err)
	}
	f.Close()

	extractDir := filepath.Join(tmpDir, "extracted")
	if _, err := runCmd(dlCtx, "", "ditto", "-xk", zipPath, extractDir); err != nil {
		return fmt.Errorf("解压更新包失败: %w", err)
	}
	newApp := filepath.Join(extractDir, "MeshBot.app")
	if _, err := os.Stat(newApp); err != nil {
		return fmt.Errorf("更新包内未找到 MeshBot.app")
	}
	_, _ = runCmd(dlCtx, "", "xattr", "-dr", "com.apple.quarantine", newApp)

	// Detached swap & relaunch after current process exits cleanly (no -n duplicate instance)
	pid := os.Getpid()
	script := fmt.Sprintf("for i in $(seq 1 25); do kill -0 %d 2>/dev/null || break; sleep 0.2; done; rm -rf %q && mv %q %q && rm -rf %q && open %q",
		pid, appBundle, newApp, appBundle, tmpDir, appBundle)
	relaunch := exec.Command("sh", "-c", script)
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

// IsVersionOlder reports whether semver string current (e.g. "0.1.18") is strictly older than target (e.g. "v0.1.20").
func IsVersionOlder(current, target string) bool {
	c := parseSemver(current)
	t := parseSemver(target)
	if t == [3]int{} {
		return false
	}
	for i := 0; i < 3; i++ {
		if c[i] != t[i] {
			return c[i] < t[i]
		}
	}
	return false
}

func parseSemver(s string) [3]int {
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	if idx := strings.IndexAny(s, " -+"); idx != -1 {
		s = s[:idx]
	}
	parts := strings.Split(s, ".")
	var out [3]int
	for i := 0; i < len(parts) && i < 3; i++ {
		n, _ := strconv.Atoi(parts[i])
		out[i] = n
	}
	return out
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
