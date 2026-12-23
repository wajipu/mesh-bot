package gitops

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"mesh-bot/internal/protocol"
)

const maxDiffBytes = 200 * 1024

// RepoState holds the inspected state of a local git repository.
type RepoState struct {
	RepoPath      string
	RepoID        string
	RepoName      string
	Branch        string
	HeadCommit    string
	BaseCommit    string
	CommitMessage string
	IsDirty       bool
	ChangedFiles  []string
	RecentCommits []protocol.CommitSummary
	Diff          string
	Fingerprint   string
}

// LocalGitUser reads global git user.name and user.email from the local machine.
func LocalGitUser(ctx context.Context) (name string, email string) {
	home, _ := os.UserHomeDir()
	if out, err := runGit(ctx, home, "config", "--get", "user.name"); err == nil {
		name = strings.TrimSpace(out)
	}
	if out, err := runGit(ctx, home, "config", "--get", "user.email"); err == nil {
		email = strings.TrimSpace(out)
	}
	return name, email
}

// DetectRepoID derives a canonical repository identifier shared across colleagues' machines.
func DetectRepoID(ctx context.Context, repoPath string) (repoID string, repoName string, err error) {
	absPath, err := filepath.Abs(repoPath)
	if err != nil {
		return "", "", err
	}
	repoName = filepath.Base(absPath)

	// Verify it's a git repo
	if _, err := runGit(ctx, absPath, "rev-parse", "--git-dir"); err != nil {
		return "", "", fmt.Errorf("not a git repository: %s", absPath)
	}

	// Prefer normalized origin remote URL so all colleagues get the same RepoID
	if remoteURL, err := runGit(ctx, absPath, "remote", "get-url", "origin"); err == nil && strings.TrimSpace(remoteURL) != "" {
		norm := normalizeRemoteURL(strings.TrimSpace(remoteURL))
		if norm != "" {
			return norm, repoName, nil
		}
	}

	// Fallback: root commit hash (identical across clones / bundles even without a remote)
	if roots, err := runGit(ctx, absPath, "rev-list", "--max-parents=0", "HEAD"); err == nil {
		lines := strings.Split(strings.TrimSpace(roots), "\n")
		if len(lines) > 0 && strings.TrimSpace(lines[0]) != "" {
			return "root:" + strings.TrimSpace(lines[0]), repoName, nil
		}
	}

	return "local:" + repoName, repoName, nil
}

func normalizeRemoteURL(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimSuffix(s, ".git")
	// Convert git@github.com:org/repo -> github.com/org/repo
	if strings.HasPrefix(s, "git@") {
		s = strings.TrimPrefix(s, "git@")
		s = strings.Replace(s, ":", "/", 1)
	}
	for _, prefix := range []string{"https://", "http://", "ssh://git@", "ssh://"} {
		s = strings.TrimPrefix(s, prefix)
	}
	return strings.ToLower(strings.Trim(s, "/"))
}

// InspectRepo reads the current branch, commits, dirty WIP state, changed files, and unified diff.
func InspectRepo(ctx context.Context, repoPath string, overrideRepoID, overrideName string) (*RepoState, error) {
	absPath, err := filepath.Abs(repoPath)
	if err != nil {
		return nil, err
	}
	repoID, repoName, err := DetectRepoID(ctx, absPath)
	if err != nil {
		return nil, err
	}
	if overrideRepoID != "" {
		repoID = overrideRepoID
	}
	if overrideName != "" {
		repoName = overrideName
	}

	branch, err := runGit(ctx, absPath, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return nil, err
	}
	branch = strings.TrimSpace(branch)

	headCommit, err := runGit(ctx, absPath, "rev-parse", "HEAD")
	if err != nil {
		return nil, err
	}
	headCommit = strings.TrimSpace(headCommit)

	commitMsg, _ := runGit(ctx, absPath, "log", "-1", "--pretty=%s")
	commitMsg = strings.TrimSpace(commitMsg)

	baseCommit := findBaseCommit(ctx, absPath, headCommit)

	statusOut, _ := runGit(ctx, absPath, "status", "--porcelain")
	isDirty := strings.TrimSpace(statusOut) != ""

	// Collect changed files: base..HEAD + dirty working tree
	fileSet := make(map[string]struct{})
	if baseCommit != "" && baseCommit != headCommit {
		if out, err := runGit(ctx, absPath, "diff", "--name-only", baseCommit, "HEAD"); err == nil {
			for _, f := range splitLines(out) {
				fileSet[f] = struct{}{}
			}
		}
	}
	if isDirty {
		if out, err := runGit(ctx, absPath, "diff", "--name-only"); err == nil {
			for _, f := range splitLines(out) {
				fileSet[f] = struct{}{}
			}
		}
		if out, err := runGit(ctx, absPath, "diff", "--cached", "--name-only"); err == nil {
			for _, f := range splitLines(out) {
				fileSet[f] = struct{}{}
			}
		}
		// Include untracked files
		for _, line := range strings.Split(statusOut, "\n") {
			if strings.HasPrefix(line, "?? ") {
				f := strings.TrimSpace(strings.TrimPrefix(line, "?? "))
				if f != "" {
					fileSet[f] = struct{}{}
				}
			}
		}
	}

	changedFiles := make([]string, 0, len(fileSet))
	for f := range fileSet {
		changedFiles = append(changedFiles, f)
	}
	sort.Strings(changedFiles)

	// Extract unified diff relative to baseCommit (includes both commits on branch and WIP edits)
	var diff string
	if baseCommit != "" && (baseCommit != headCommit || isDirty) {
		diff, _ = runGit(ctx, absPath, "diff", "--no-ext-diff", baseCommit)
	}
	if strings.TrimSpace(diff) == "" {
		// Fallback to last commit patch so self-review on main still works
		diff, _ = runGit(ctx, absPath, "show", "--format=", "--patch", "--no-ext-diff", "HEAD")
		if len(changedFiles) == 0 {
			if out, err := runGit(ctx, absPath, "show", "--format=", "--name-only", "HEAD"); err == nil {
				changedFiles = splitLines(out)
			}
		}
	}
	if len(diff) > maxDiffBytes {
		diff = diff[:maxDiffBytes] + "\n... [diff truncated at 200KB]\n"
	}

	var recentCommits []protocol.CommitSummary
	if logOut, lerr := runGit(ctx, absPath, "log", "-n", "5", "--pretty=format:%h%x1f%an%x1f%s%x1f%cd", "--date=format:%m-%d %H:%M"); lerr == nil {
		for _, line := range strings.Split(strings.TrimSpace(logOut), "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			parts := strings.Split(line, "\x1f")
			if len(parts) >= 3 {
				ts := ""
				if len(parts) >= 4 {
					ts = strings.TrimSpace(parts[3])
				}
				recentCommits = append(recentCommits, protocol.CommitSummary{
					ShortSHA:  strings.TrimSpace(parts[0]),
					Author:    strings.TrimSpace(parts[1]),
					Message:   strings.TrimSpace(parts[2]),
					Timestamp: ts,
				})
			}
		}
	}

	sum := sha256.Sum256([]byte(branch + "\n" + headCommit + "\n" + diff))
	fp := hex.EncodeToString(sum[:8])

	return &RepoState{
		RepoPath:      absPath,
		RepoID:        repoID,
		RepoName:      repoName,
		Branch:        branch,
		HeadCommit:    headCommit,
		BaseCommit:    baseCommit,
		CommitMessage: commitMsg,
		IsDirty:       isDirty,
		ChangedFiles:  changedFiles,
		RecentCommits: recentCommits,
		Diff:          diff,
		Fingerprint:   fp,
	}, nil
}

func findBaseCommit(ctx context.Context, repoPath, headCommit string) string {
	// Prefer the current branch's own upstream tracking ref (e.g. origin/feature/huifu-integration)
	// when colleagues collaborate on the same shared branch, so diffs only include each developer's
	// own unpushed commits & local WIP instead of 200+ already-shared commits from master!
	if up, err := runGit(ctx, repoPath, "rev-parse", "--verify", "--quiet", "@{upstream}"); err == nil {
		up = strings.TrimSpace(up)
		if up != "" {
			if mb, err := runGit(ctx, repoPath, "merge-base", "HEAD", up); err == nil {
				mb = strings.TrimSpace(mb)
				if mb != "" {
					return mb
				}
			}
		}
	}

	candidates := []string{"origin/main", "origin/master", "main", "master"}
	for _, ref := range candidates {
		if _, err := runGit(ctx, repoPath, "rev-parse", "--verify", "--quiet", ref); err == nil {
			if mb, err := runGit(ctx, repoPath, "merge-base", "HEAD", ref); err == nil {
				mb = strings.TrimSpace(mb)
				if mb != "" && mb != headCommit {
					return mb
				}
			}
		}
	}
	if parent, err := runGit(ctx, repoPath, "rev-parse", "--verify", "--quiet", "HEAD~1"); err == nil {
		parent = strings.TrimSpace(parent)
		if parent != "" {
			return parent
		}
	}
	return headCommit
}

// CheckTextConflicts checks whether incomingSnapshot's diff conflicts textually with
// the local repository (including local commits and uncommitted WIP) WITHOUT modifying
// the local working tree or git index.
func CheckTextConflicts(ctx context.Context, localRepoPath string, localState *RepoState, incoming protocol.ChangeSnapshot) ([]protocol.TextConflict, error) {
	if strings.TrimSpace(incoming.Diff) == "" {
		return nil, nil
	}
	// Identical snapshot fingerprint -> identical code, zero conflict
	if incoming.Fingerprint != "" && incoming.Fingerprint == localState.Fingerprint {
		return nil, nil
	}
	// Same commit and at most one side has uncommitted WIP -> zero conflict
	if incoming.HeadCommit != "" && incoming.HeadCommit == localState.HeadCommit && (!incoming.IsWIP || !localState.IsDirty) {
		return nil, nil
	}
	// If both working trees are clean and one commit is a direct ancestor of the other (fast-forward), zero conflict
	if !localState.IsDirty && !incoming.IsWIP && incoming.HeadCommit != "" && localState.HeadCommit != "" {
		if _, err := runGit(ctx, localRepoPath, "merge-base", "--is-ancestor", incoming.HeadCommit, localState.HeadCommit); err == nil {
			return nil, nil
		}
		if _, err := runGit(ctx, localRepoPath, "merge-base", "--is-ancestor", localState.HeadCommit, incoming.HeadCommit); err == nil {
			return nil, nil
		}
	}

	// Fast-path: if incoming's HeadCommit is already present in local git object store and
	// local working tree is clean, we can use `git merge-tree --write-tree` directly in memory!
	if !localState.IsDirty && !incoming.IsWIP && incoming.HeadCommit != "" {
		if _, err := runGit(ctx, localRepoPath, "cat-file", "-e", incoming.HeadCommit+"^{commit}"); err == nil {
			return checkWithMergeTree(ctx, localRepoPath, localState.HeadCommit, incoming.HeadCommit)
		}
	}

	// General zero-pollution path (works for unpushed commits + uncommitted WIP):
	// If local already contains incoming's HeadCommit and incoming has no WIP, nothing new to apply.
	if !incoming.IsWIP && incoming.HeadCommit != "" {
		if _, err := runGit(ctx, localRepoPath, "merge-base", "--is-ancestor", incoming.HeadCommit, localState.HeadCommit); err == nil {
			return nil, nil
		}
	}

	// Create an isolated detached temp worktree at HEAD, mirror dirty files into it,
	// and test applying the incoming patch with `git apply --check --3way`.
	tmpDir, err := os.MkdirTemp("", "mesh-bot-check-*")
	if err != nil {
		return fallbackFileOverlap(localState.ChangedFiles, incoming.ChangedFiles), err
	}
	defer os.RemoveAll(tmpDir)

	if _, err := runGit(ctx, localRepoPath, "worktree", "add", "--detach", "--no-checkout", tmpDir, "HEAD"); err != nil {
		return fallbackFileOverlap(localState.ChangedFiles, incoming.ChangedFiles), nil
	}
	defer func() {
		_, _ = runGit(context.Background(), localRepoPath, "worktree", "remove", "--force", tmpDir)
	}()

	// Checkout files in temp worktree
	if _, err := runGit(ctx, tmpDir, "checkout", "--force", "HEAD"); err != nil {
		return fallbackFileOverlap(localState.ChangedFiles, incoming.ChangedFiles), nil
	}

	// Mirror any dirty/staged WIP files from localRepoPath into tmpDir
	if localState.IsDirty {
		for _, rel := range localState.ChangedFiles {
			src := filepath.Join(localRepoPath, rel)
			dst := filepath.Join(tmpDir, rel)
			data, err := os.ReadFile(src)
			if err != nil {
				if os.IsNotExist(err) {
					_ = os.Remove(dst)
				}
				continue
			}
			_ = os.MkdirAll(filepath.Dir(dst), 0o755)
			_ = os.WriteFile(dst, data, 0o644)
		}
	}

	patchFile := filepath.Join(tmpDir, ".mesh-bot-incoming.patch")
	if err := os.WriteFile(patchFile, []byte(incoming.Diff), 0o600); err != nil {
		return nil, err
	}

	// Run `git apply --check --3way` so already-identical hunks don't produce false-positive conflicts
	cmd := exec.CommandContext(ctx, "git", "-c", "core.quotepath=false", "apply", "--check", "--3way", "--verbose", patchFile)
	cmd.Dir = tmpDir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		conflicts := parseGitApplyErrors(stderr.String(), localState.ChangedFiles, incoming.ChangedFiles)
		return conflicts, nil
	}

	return nil, nil
}

func checkWithMergeTree(ctx context.Context, repoPath, headA, headB string) ([]protocol.TextConflict, error) {
	cmd := exec.CommandContext(ctx, "git", "merge-tree", "--write-tree", "--name-only", headA, headB)
	cmd.Dir = repoPath
	out, err := cmd.CombinedOutput()
	if err == nil {
		return nil, nil // Clean merge!
	}
	lines := splitLines(string(out))
	var conflicts []protocol.TextConflict
	// git merge-tree outputs tree OID on line 0, then conflicted filenames, then messages
	for i, line := range lines {
		if i == 0 {
			continue
		}
		if strings.HasPrefix(line, "CONFLICT") {
			continue
		}
		if line != "" && !strings.Contains(line, " ") {
			conflicts = append(conflicts, protocol.TextConflict{
				File:   line,
				Reason: "git merge-tree 检测到文本合并冲突",
			})
		}
	}
	if len(conflicts) == 0 {
		conflicts = append(conflicts, protocol.TextConflict{
			File:    "(multiple)",
			Reason:  "git merge-tree 检测到合并冲突",
			Excerpt: strings.TrimSpace(string(out)),
		})
	}
	return conflicts, nil
}

var patchFailedRe = regexp.MustCompile(`(?m)^error: patch failed: ([^:\n]+):(\d+)`)
var patchNotApplyRe = regexp.MustCompile(`(?m)^error: ([^:\n]+): patch does not apply`)
var alreadyExistsRe = regexp.MustCompile(`(?m)^error: ([^:\n]+): already exists in working directory`)

func parseGitApplyErrors(stderr string, localFiles, incomingFiles []string) []protocol.TextConflict {
	seen := make(map[string]bool)
	var conflicts []protocol.TextConflict

	for _, m := range patchFailedRe.FindAllStringSubmatch(stderr, -1) {
		file, line := m[1], m[2]
		if !seen[file] {
			seen[file] = true
			conflicts = append(conflicts, protocol.TextConflict{
				File:    file,
				Reason:  fmt.Sprintf("文本合并冲突（约第 %s 行附近，双方改动重叠）", line),
				Excerpt: trimExcerpt(stderr),
			})
		}
	}
	for _, m := range patchNotApplyRe.FindAllStringSubmatch(stderr, -1) {
		file := m[1]
		if !seen[file] {
			seen[file] = true
			conflicts = append(conflicts, protocol.TextConflict{
				File:    file,
				Reason:  "文本合并冲突（补丁无法无冲突合入当前本地代码）",
				Excerpt: trimExcerpt(stderr),
			})
		}
	}
	for _, m := range alreadyExistsRe.FindAllStringSubmatch(stderr, -1) {
		file := m[1]
		if !seen[file] {
			seen[file] = true
			conflicts = append(conflicts, protocol.TextConflict{
				File:    file,
				Reason:  "同名新增文件冲突（双方都创建了该文件）",
				Excerpt: trimExcerpt(stderr),
			})
		}
	}
	if len(conflicts) == 0 {
		overlaps := fallbackFileOverlap(localFiles, incomingFiles)
		if len(overlaps) > 0 {
			return overlaps
		}
		conflicts = append(conflicts, protocol.TextConflict{
			File:    "(patch)",
			Reason:  "补丁合入预检失败（可能基线提交不一致或存在上下文冲突）",
			Excerpt: trimExcerpt(stderr),
		})
	}
	return conflicts
}

func fallbackFileOverlap(localFiles, incomingFiles []string) []protocol.TextConflict {
	localSet := make(map[string]bool, len(localFiles))
	for _, f := range localFiles {
		localSet[f] = true
	}
	var out []protocol.TextConflict
	for _, f := range incomingFiles {
		if localSet[f] {
			out = append(out, protocol.TextConflict{
				File:   f,
				Reason: "双方同时修改了同一文件",
			})
		}
	}
	return out
}

func trimExcerpt(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 500 {
		return s[:500] + "..."
	}
	return s
}

// InstallPostCommitHook installs a non-blocking git post-commit hook that notifies the local mesh-bot agent.
func InstallPostCommitHook(repoPath, localAPIAddr string) error {
	gitDir, err := runGit(context.Background(), repoPath, "rev-parse", "--git-dir")
	if err != nil {
		return err
	}
	gitDir = strings.TrimSpace(gitDir)
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(repoPath, gitDir)
	}
	hooksDir := filepath.Join(gitDir, "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		return err
	}
	hookPath := filepath.Join(hooksDir, "post-commit")
	absRepo, _ := filepath.Abs(repoPath)

	marker := "# mesh-bot-post-commit"
	snippet := fmt.Sprintf("\n%s\n(curl -sS -m 2 -X POST \"http://%s/api/v1/trigger/commit\" -H 'Content-Type: application/json' -d '{\"repo_path\":\"%s\"}' >/dev/null 2>&1 &)\n",
		marker, localAPIAddr, absRepo)

	existing, err := os.ReadFile(hookPath)
	if err == nil {
		if strings.Contains(string(existing), marker) {
			return nil // Already installed
		}
		updated := string(existing) + snippet
		return os.WriteFile(hookPath, []byte(updated), 0o755)
	}
	content := "#!/bin/sh\n" + snippet
	return os.WriteFile(hookPath, []byte(content), 0o755)
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
	}
	gitArgs := append([]string{"-c", "core.quotepath=false"}, args...)
	cmd := exec.CommandContext(ctx, "git", gitArgs...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

func splitLines(s string) []string {
	var res []string
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			res = append(res, line)
		}
	}
	return res
}
