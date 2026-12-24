package ai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"mesh-bot/internal/config"
	"mesh-bot/internal/protocol"
)

// Options configures the local AI CLI runner (aligned with koklam-pr-bot).
type Options struct {
	Provider        string                              // auto, codex, claude, agy, pi, opencode, gemini, mock, disabled, or custom key
	Fallback        string                              // optional backup CLI if primary fails/times out
	Model           string                              // optional model override
	ReasoningEffort string                              // low, medium, high
	BinOverrides    map[string]string                   // optional explicit binary path per provider
	CustomAgents    map[string]config.CustomAgentConfig // custom local CLI templates
	TimeoutSec      int
	MaxDiffChars    int
}

// Runner invokes the developer's local AI CLI (codex / claude / agy / pi / opencode / gemini) or mock mode.
type Runner struct {
	opts Options
}

// NewRunner creates an AI CLI runner from Options.
func NewRunner(opts Options) *Runner {
	if opts.Provider == "" {
		opts.Provider = "auto"
	}
	if opts.TimeoutSec <= 0 {
		opts.TimeoutSec = 240
	}
	if opts.MaxDiffChars <= 0 {
		opts.MaxDiffChars = 60000
	}
	if opts.ReasoningEffort == "" {
		opts.ReasoningEffort = "medium"
	}
	return &Runner{opts: opts}
}

var autoProviderOrder = []string{"codex", "claude", "agy", "pi", "opencode", "gemini"}

// ResolvedProvider returns the active CLI name that will be used.
func (r *Runner) ResolvedProvider() string {
	if r.opts.Provider != "auto" {
		return r.opts.Provider
	}
	for _, candidate := range autoProviderOrder {
		if r.ResolveBinary(candidate) != "" {
			return candidate
		}
	}
	return "mock"
}

// ResolveBinary finds the executable path for a provider, checking explicit overrides,
// current PATH, and common macOS GUI-missing locations (~/.local/bin, ~/.nvm, /opt/homebrew/bin).
func (r *Runner) ResolveBinary(provider string) string {
	if r.opts.BinOverrides != nil {
		if custom := strings.TrimSpace(r.opts.BinOverrides[provider]); custom != "" {
			if st, err := os.Stat(custom); err == nil && !st.IsDir() {
				return custom
			}
		}
	}
	if p, err := exec.LookPath(provider); err == nil {
		return p
	}
	for _, dir := range extraSearchDirs() {
		candidate := filepath.Join(dir, provider)
		if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
			return candidate
		}
	}
	return ""
}

func extraSearchDirs() []string {
	home, _ := os.UserHomeDir()
	var dirs []string
	if home != "" {
		dirs = append(dirs, filepath.Join(home, ".local", "bin"))
		// Include nvm node versions (newest first)
		if matches, err := filepath.Glob(filepath.Join(home, ".nvm", "versions", "node", "*", "bin")); err == nil && len(matches) > 0 {
			sort.Sort(sort.Reverse(sort.StringSlice(matches)))
			dirs = append(dirs, matches...)
		}
		dirs = append(dirs, filepath.Join(home, "bin"), filepath.Join(home, "go", "bin"))
	}
	dirs = append(dirs, "/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin")
	return dirs
}

func enrichedEnv() []string {
	env := os.Environ()
	extra := extraSearchDirs()
	curPath := os.Getenv("PATH")
	merged := strings.Join(append(extra, curPath), string(os.PathListSeparator))
	out := make([]string, 0, len(env)+1)
	replaced := false
	for _, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			out = append(out, "PATH="+merged)
			replaced = true
		} else {
			out = append(out, kv)
		}
	}
	if !replaced {
		out = append(out, "PATH="+merged)
	}
	return out
}

// SelfReviewResult is the structured output from reviewing a developer's own commit/WIP.
type SelfReviewResult struct {
	Verdict   string                `json:"verdict"` // PASS, WARN, CHANGES_REQUESTED, NEEDS_DECISION
	Status    protocol.ReviewStatus `json:"status"`  // pass, warn, issues, needs_decision
	Summary   string                `json:"summary"`
	Findings  []protocol.Finding    `json:"findings"`
	FixPrompt string                `json:"fix_prompt"`
}

// SemanticConflictResult is the structured output from comparing an incoming peer's diff against local changes.
type SemanticConflictResult struct {
	HasConflict bool               `json:"has_conflict"`
	Summary     string             `json:"summary"`
	Conflicts   []protocol.Finding `json:"conflicts"`
	FixPrompt   string             `json:"fix_prompt"`
}

// LineCallback receives real-time output lines streamed from the local AI CLI while running.
type LineCallback func(line string)

// SelfReview reviews the local developer's commit or WIP diff (inspired by koklam-pr-bot's review standard).
func (r *Runner) SelfReview(ctx context.Context, repoPath string, snap protocol.ChangeSnapshot, onLine LineCallback) (*SelfReviewResult, string, error) {
	prov := r.ResolvedProvider()
	if prov == "disabled" {
		return &SelfReviewResult{
			Status:  protocol.ReviewPass,
			Summary: "AI 自检已关闭",
		}, prov, nil
	}
	if prov == "mock" {
		return mockSelfReview(snap), prov, nil
	}

	wipTag := "本地提交"
	if snap.IsWIP {
		wipTag = "含未提交 WIP 改动"
	}

	teamSection := ""
	if strings.TrimSpace(snap.TeamContext) != "" {
		teamSection = "\n【团队已在飞书群/工单确认的口径与分工（重要）】\n" +
			strings.TrimSpace(snap.TeamContext) +
			"\n⚠️ 严格遵守上述已确认分工：凡是团队已明确拍板接受、或已明确交接给其他纵线/负责人跟进的事项，**严禁重复报 CHANGES_REQUESTED 阻断本纵线**！\n"
	}

	prompt := fmt.Sprintf(`你是资深代码审查 Bot（风格参考 KoKLam PR Bot）。请对以下【%s】执行精准、克制、高信噪比的代码审查。

【仓库与分支】
- 仓库：%s
- 分支：%s（提交：%s）
- 改动文件（%d 个）：
%s
%s
【审查原则】
1. 只报告真实风险：逻辑 Bug、空指针/越界、并发竞态、资源泄漏、安全漏洞、破坏性接口/数据结构变更、遗漏错误处理。
2. 不要吹毛求疵（忽略纯格式、命名偏好等无关紧要的噪音）；更不要对团队已在飞书群明确拍板或已交接给其他纵线的事项反复追问阻断。
3. 结论分级（四选一）：
   - "PASS"：无阻塞问题，可安全继续或合入
   - "WARN"：有轻微建议/待确认点，但不阻塞
   - "CHANGES_REQUESTED"：存在明确 Bug、安全风险或破坏性问题，必须修复
   - "NEEDS_DECISION"：涉及业务口径、接口契约变更或架构取舍，需要开发者/队友拍板

【Diff】
%s

请严格仅输出一个合法的 JSON 对象（不要输出额外寒暄或解释）：
{
  "verdict": "PASS" | "WARN" | "CHANGES_REQUESTED" | "NEEDS_DECISION",
  "summary": "一句简洁中文总结（30字以内）",
  "findings": [
    {"severity": "high|medium|low", "file": "文件路径", "line": 0, "title": "问题标题", "detail": "具体原因与影响", "suggestion": "明确修复建议"}
  ],
  "fix_prompt": "若有问题，生成一段可直接粘贴给本地 AI 编程助手的精准修复指令；无问题留空"
}`, wipTag, snap.RepoName, snap.Branch, snap.CommitMessage, len(snap.ChangedFiles),
		strings.Join(snap.ChangedFiles, "\n"), teamSection, truncateDiff(snap.Diff, r.opts.MaxDiffChars))

	out, usedProv, err := r.execWithFallback(ctx, prov, repoPath, prompt, onLine)
	if err != nil {
		return nil, usedProv, err
	}
	var res SelfReviewResult
	if err := extractJSON(out, &res); err != nil {
		return &SelfReviewResult{
			Status:  protocol.ReviewWarn,
			Summary: strings.TrimSpace(truncateDiff(out, 220)),
		}, usedProv, nil
	}
	res.Status = mapVerdictToStatus(res.Verdict, res.Status, len(res.Findings))
	return &res, usedProv, nil
}

// CheckSemanticConflict analyzes whether incoming peer A's diff semantically conflicts with
// local peer B's uncommitted/branch changes.
func (r *Runner) CheckSemanticConflict(ctx context.Context, repoPath string, incoming protocol.ChangeSnapshot, localBranch, localDiff string, localFiles []string, textConflicts []protocol.TextConflict, onLine LineCallback) (*SemanticConflictResult, string, error) {
	prov := r.ResolvedProvider()
	if prov == "disabled" {
		return &SemanticConflictResult{HasConflict: false, Summary: "AI 语义检查已关闭"}, prov, nil
	}
	if prov == "mock" {
		return mockSemanticCheck(incoming, localFiles, localDiff, textConflicts), prov, nil
	}

	halfMax := r.opts.MaxDiffChars / 2
	if halfMax < 15000 {
		halfMax = 15000
	}

	prompt := fmt.Sprintf(`你是内网多人协同「护盘冲突检测 Bot」。同事 %s 在分支 %s 上有新改动，而我当前正在分支 %s 上开发。
请重点判断：即使双方改的不是同一行、甚至不是同一个文件，同事 %s 的改动是否与我本地改动存在【语义 / 接口 / 契约 / 逻辑冲突】？

重点排查：
1. 函数签名、参数顺序/类型、返回值变更，而我本地仍在按旧签名调用
2. 结构体/DTO/JSON 字段重命名、删除或语义变化
3. 路由、事件名、配置键、状态枚举或数据库字段约定冲突
4. 同一业务流程中的互斥逻辑修改

【同事 %s 的改动文件】
%s

【同事 %s 的 Diff】
%s

【我本地（分支 %s）的改动文件】
%s

【我本地的 Diff】
%s

【已检测到的 L1 文本合并冲突数】：%d

请严格仅输出一个合法的 JSON 对象（不要输出其他说明）：
{
  "has_conflict": true | false,
  "summary": "一句简洁中文总结是否存在语义冲突及影响（35字以内）",
  "conflicts": [
    {"severity": "high|medium|low", "file": "相关文件", "title": "冲突点标题", "detail": "说明对方改了什么、我这边依赖什么", "suggestion": "具体的对齐/修复建议"}
  ],
  "fix_prompt": "若存在冲突，生成一段可直接粘贴给我本地 AI 编程助手的适配/解决指令；无冲突留空"
}`,
		incoming.DisplayName, incoming.Branch, localBranch,
		incoming.DisplayName,
		incoming.DisplayName, strings.Join(incoming.ChangedFiles, "\n"),
		incoming.DisplayName, truncateDiff(incoming.Diff, halfMax),
		localBranch, strings.Join(localFiles, "\n"),
		truncateDiff(localDiff, halfMax),
		len(textConflicts))

	out, usedProv, err := r.execWithFallback(ctx, prov, repoPath, prompt, onLine)
	if err != nil {
		return nil, usedProv, err
	}
	var res SemanticConflictResult
	if err := extractJSON(out, &res); err != nil {
		return &SemanticConflictResult{
			HasConflict: false,
			Summary:     strings.TrimSpace(truncateDiff(out, 220)),
		}, usedProv, nil
	}
	return &res, usedProv, nil
}

// AutoFix invokes the developer's local AI CLI in workspace-write mode to fix issues found during self-review.
// If rep.AgentSession (e.g. "agy:<id>", "claude:<id>", "codex:<id>") is present, it attempts to resume
// the originating agent session first and seamlessly falls back to a fresh local CLI session on failure.
func (r *Runner) AutoFix(ctx context.Context, repoPath string, rep protocol.ReviewReport, round, maxRounds int, onLine LineCallback) (string, string, error) {
	prov := r.ResolvedProvider()
	if prov == "disabled" || prov == "mock" {
		return "mock/disabled mode skipped auto-fix", prov, nil
	}

	var findingsText strings.Builder
	for i, f := range rep.Findings {
		fmt.Fprintf(&findingsText, "%d. [%s] %s (%s:%d)\n   原因: %s\n   建议: %s\n",
			i+1, f.Severity, f.Title, f.File, f.Line, f.Detail, f.Suggestion)
	}

	prompt := fmt.Sprintf(`你是自动修复 Bot（第 %d/%d 轮，风格参考 KoKLam PR Bot）。
请在当前本地 Git 仓库（分支 %s）中，针对以下自检发现的问题做精准、最小化修改（不要做无关重构，不要 git push）：

【问题总结】
%s

【具体问题列表】
%s

【修复指引】
%s

修改完成后，请简要总结你修改了哪些文件、如何修复，并确保代码可通过基础编译/语法检查。`,
		round, maxRounds, rep.Branch, rep.Summary, findingsText.String(), rep.FixPrompt)

	if kind, sessID := parseAgentSession(rep.AgentSession); kind != "" && sessID != "" {
		if onLine != nil {
			onLine(fmt.Sprintf("[session] 尝试恢复原会话 %s:%s 原地修复...", kind, sessID))
		}
		if out, err := r.execResumeSession(ctx, kind, sessID, repoPath, prompt, onLine); err == nil {
			return strings.TrimSpace(out), kind + ":resume", nil
		} else if onLine != nil {
			onLine(fmt.Sprintf("[session] 原会话恢复失败 (%v)，自动降级新开 %s 会话修复...", err, prov))
		}
	}

	out, err := r.execCLIWrite(ctx, prov, repoPath, prompt, onLine)
	if err != nil {
		return "", prov, err
	}
	return strings.TrimSpace(out), prov, nil
}

func parseAgentSession(raw string) (kind, id string) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", ""
	}
	parts := strings.SplitN(s, ":", 2)
	if len(parts) != 2 {
		return "", ""
	}
	return strings.ToLower(strings.TrimSpace(parts[0])), strings.TrimSpace(parts[1])
}

func (r *Runner) execResumeSession(ctx context.Context, kind, sessID, workDir, prompt string, onLine LineCallback) (string, error) {
	bin := r.ResolveBinary(kind)
	if bin == "" {
		return "", fmt.Errorf("未找到原会话 CLI: %s", kind)
	}
	timeout := r.opts.TimeoutSec
	if timeout < 300 {
		timeout = 300
	}
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()

	var cmd *exec.Cmd
	switch kind {
	case "agy":
		args := []string{"--conversation", sessID, "-p", "--mode", "accept-edits", "--output-format", "text", "--disable-slash-commands"}
		cmd = exec.CommandContext(runCtx, bin, args...)
		cmd.Stdin = strings.NewReader(prompt)
	case "claude":
		args := []string{"--resume", sessID, "-p", "--permission-mode", "acceptEdits", "--output-format", "text"}
		cmd = exec.CommandContext(runCtx, bin, args...)
		cmd.Stdin = strings.NewReader(prompt)
	case "codex":
		args := []string{"exec", "resume", "-c", `approvals_reviewer="auto_review"`, sessID, "-"}
		cmd = exec.CommandContext(runCtx, bin, args...)
		cmd.Stdin = strings.NewReader(prompt)
	default:
		return "", fmt.Errorf("暂不支持恢复 %s 会话", kind)
	}

	if workDir != "" {
		cmd.Dir = workDir
	}
	cmd.Env = enrichedEnv()

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", err
	}
	var stdoutBuf, stderrBuf bytes.Buffer
	var wg sync.WaitGroup
	readStream := func(rc io.Reader, buf *bytes.Buffer) {
		defer wg.Done()
		sc := bufio.NewScanner(rc)
		sc.Buffer(make([]byte, 32*1024), 2*1024*1024)
		for sc.Scan() {
			line := sc.Text()
			buf.WriteString(line)
			buf.WriteByte('\n')
			if onLine != nil {
				if trimmed := strings.TrimSpace(line); trimmed != "" {
					onLine(trimmed)
				}
			}
		}
	}
	wg.Add(2)
	go readStream(stdoutPipe, &stdoutBuf)
	go readStream(stderrPipe, &stderrBuf)
	wg.Wait()
	if err := cmd.Wait(); err != nil {
		return "", fmt.Errorf("%s resume 失败: %w (%s)", kind, err, truncateDiff(strings.TrimSpace(stderrBuf.String()), 240))
	}
	return stdoutBuf.String(), nil
}

func (r *Runner) execCLIWrite(ctx context.Context, provider, workDir, prompt string, onLine LineCallback) (string, error) {
	bin := r.ResolveBinary(provider)
	if bin == "" {
		return "", fmt.Errorf("未找到本地 AI CLI: %s", provider)
	}
	timeout := r.opts.TimeoutSec
	if timeout < 300 {
		timeout = 300
	}
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()

	var cmd *exec.Cmd
	switch provider {
	case "codex":
		args := []string{"exec", "--ephemeral", "--approve-for-me", "--skip-git-repo-check"}
		if r.opts.Model != "" {
			args = append(args, "-m", r.opts.Model)
		}
		if r.opts.ReasoningEffort != "" {
			args = append(args, "-c", "model_reasoning_effort="+r.opts.ReasoningEffort)
		}
		args = append(args, "-")
		cmd = exec.CommandContext(runCtx, bin, args...)
		cmd.Stdin = strings.NewReader(prompt)
	case "claude":
		args := []string{"-p", "--permission-mode", "acceptEdits", "--output-format", "text"}
		if r.opts.Model != "" {
			args = append(args, "--model", r.opts.Model)
		}
		cmd = exec.CommandContext(runCtx, bin, args...)
		cmd.Stdin = strings.NewReader(prompt)
	case "agy":
		args := []string{"-p", "--mode", "accept-edits", "--output-format", "text", "--disable-slash-commands"}
		if r.opts.Model != "" {
			args = append(args, "--model", r.opts.Model)
		}
		cmd = exec.CommandContext(runCtx, bin, args...)
		cmd.Stdin = strings.NewReader(prompt)
	default:
		return r.execCLI(ctx, provider, workDir, prompt, onLine)
	}

	if workDir != "" {
		cmd.Dir = workDir
	}
	cmd.Env = enrichedEnv()

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("%s 自动修复启动失败: %w", provider, err)
	}

	var (
		stdoutBuf bytes.Buffer
		stderrBuf bytes.Buffer
		wg        sync.WaitGroup
	)
	readStream := func(rc io.Reader, buf *bytes.Buffer) {
		defer wg.Done()
		sc := bufio.NewScanner(rc)
		sc.Buffer(make([]byte, 32*1024), 2*1024*1024)
		for sc.Scan() {
			line := sc.Text()
			buf.WriteString(line)
			buf.WriteByte('\n')
			if onLine != nil {
				if trimmed := strings.TrimSpace(line); trimmed != "" {
					onLine(trimmed)
				}
			}
		}
	}
	wg.Add(2)
	go readStream(stdoutPipe, &stdoutBuf)
	go readStream(stderrPipe, &stderrBuf)
	wg.Wait()

	if err := cmd.Wait(); err != nil {
		return "", fmt.Errorf("%s 自动修复失败: %w (%s)", provider, err, truncateDiff(strings.TrimSpace(stderrBuf.String()), 300))
	}
	return stdoutBuf.String(), nil
}

func (r *Runner) execWithFallback(ctx context.Context, primary, workDir, prompt string, onLine LineCallback) (string, string, error) {
	out, err := r.execCLI(ctx, primary, workDir, prompt, onLine)
	if err == nil {
		return out, primary, nil
	}
	fb := strings.TrimSpace(r.opts.Fallback)
	if fb != "" && fb != primary && fb != "disabled" {
		if onLine != nil {
			onLine(fmt.Sprintf("[fallback] %s 失败，自动切换至 %s...", primary, fb))
		}
		if fbOut, fbErr := r.execCLI(ctx, fb, workDir, prompt, onLine); fbErr == nil {
			return fbOut, fb, nil
		}
	}
	return "", primary, err
}

func (r *Runner) execCLI(ctx context.Context, provider, workDir, prompt string, onLine LineCallback) (string, error) {
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(r.opts.TimeoutSec)*time.Second)
	defer cancel()

	// Check custom_agents template first
	if custom, ok := r.opts.CustomAgents[provider]; ok && strings.TrimSpace(custom.Command) != "" {
		bin := r.ResolveBinary(custom.Command)
		if bin == "" {
			bin = custom.Command
		}
		args := append([]string(nil), custom.Args...)
		if !custom.UseStdin {
			args = append(args, prompt)
		}
		cmd := exec.CommandContext(runCtx, bin, args...)
		if custom.UseStdin {
			cmd.Stdin = strings.NewReader(prompt)
		}
		if workDir != "" {
			cmd.Dir = workDir
		}
		cmd.Env = enrichedEnv()
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return "", fmt.Errorf("custom agent %s 失败: %w (%s)", provider, err, truncateDiff(strings.TrimSpace(stderr.String()), 300))
		}
		return stdout.String(), nil
	}

	bin := r.ResolveBinary(provider)
	if bin == "" {
		return "", fmt.Errorf("未找到本地 AI CLI: %s（请检查 PATH 或在 ~/.mesh-bot/config.json 配置 ai_bins）", provider)
	}

	var (
		cmd         *exec.Cmd
		outFilePath string
	)

	switch provider {
	case "codex":
		tmp, err := os.CreateTemp("", "mesh-bot-codex-out-*.txt")
		if err == nil {
			outFilePath = tmp.Name()
			_ = tmp.Close()
			defer os.Remove(outFilePath)
		}
		args := []string{"exec", "--ephemeral", "--skip-git-repo-check", "-s", "read-only"}
		if r.opts.Model != "" {
			args = append(args, "-m", r.opts.Model)
		}
		if r.opts.ReasoningEffort != "" {
			args = append(args, "-c", "model_reasoning_effort="+r.opts.ReasoningEffort)
		}
		if outFilePath != "" {
			args = append(args, "-o", outFilePath)
		}
		args = append(args, "-") // read prompt from stdin
		cmd = exec.CommandContext(runCtx, bin, args...)
		cmd.Stdin = strings.NewReader(prompt)

	case "claude":
		args := []string{"-p", "--output-format", "text"}
		if r.opts.Model != "" {
			args = append(args, "--model", r.opts.Model)
		}
		cmd = exec.CommandContext(runCtx, bin, args...)
		cmd.Stdin = strings.NewReader(prompt)

	case "agy":
		args := []string{"-p", "--output-format", "text", "--disable-slash-commands"}
		if r.opts.Model != "" {
			args = append(args, "--model", r.opts.Model)
		}
		if r.opts.ReasoningEffort != "" {
			args = append(args, "--effort", r.opts.ReasoningEffort)
		}
		cmd = exec.CommandContext(runCtx, bin, args...)
		cmd.Stdin = strings.NewReader(prompt)

	case "pi":
		args := []string{"-p"}
		if r.opts.Model != "" {
			args = append(args, "--model", r.opts.Model)
		}
		cmd = exec.CommandContext(runCtx, bin, args...)
		cmd.Stdin = strings.NewReader(prompt)

	case "opencode":
		args := []string{"run"}
		if r.opts.Model != "" {
			args = append(args, "--model", r.opts.Model)
		}
		args = append(args, prompt)
		cmd = exec.CommandContext(runCtx, bin, args...)

	case "gemini":
		args := []string{"-p"}
		if r.opts.Model != "" {
			args = append(args, "--model", r.opts.Model)
		}
		cmd = exec.CommandContext(runCtx, bin, args...)
		cmd.Stdin = strings.NewReader(prompt)

	default:
		return "", fmt.Errorf("不支持的 AI CLI: %s", provider)
	}

	if workDir != "" {
		cmd.Dir = workDir
	}
	cmd.Env = enrichedEnv()

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("%s 启动失败: %w", provider, err)
	}

	var (
		stdoutBuf bytes.Buffer
		stderrBuf bytes.Buffer
		wg        sync.WaitGroup
	)
	readStream := func(rc io.Reader, buf *bytes.Buffer) {
		defer wg.Done()
		sc := bufio.NewScanner(rc)
		sc.Buffer(make([]byte, 32*1024), 2*1024*1024)
		for sc.Scan() {
			line := sc.Text()
			buf.WriteString(line)
			buf.WriteByte('\n')
			if onLine != nil {
				trimmed := strings.TrimSpace(line)
				if trimmed != "" {
					onLine(trimmed)
				}
			}
		}
	}
	wg.Add(2)
	go readStream(stdoutPipe, &stdoutBuf)
	go readStream(stderrPipe, &stderrBuf)
	wg.Wait()

	if err := cmd.Wait(); err != nil {
		if runCtx.Err() == context.DeadlineExceeded {
			return "", fmt.Errorf("%s 执行超时（>%ds）", provider, r.opts.TimeoutSec)
		}
		return "", fmt.Errorf("%s 执行失败: %w (%s)", provider, err, truncateDiff(strings.TrimSpace(stderrBuf.String()), 300))
	}

	if outFilePath != "" {
		if data, err := os.ReadFile(outFilePath); err == nil && len(bytes.TrimSpace(data)) > 0 {
			return string(data), nil
		}
	}
	return stdoutBuf.String(), nil
}

func mapVerdictToStatus(verdict string, fallback protocol.ReviewStatus, findingCount int) protocol.ReviewStatus {
	switch strings.ToUpper(strings.TrimSpace(verdict)) {
	case "PASS":
		return protocol.ReviewPass
	case "WARN":
		return protocol.ReviewWarn
	case "CHANGES_REQUESTED", "ISSUES", "FAIL":
		return protocol.ReviewIssues
	case "NEEDS_DECISION":
		return protocol.ReviewNeedsDecision
	}
	if fallback != "" {
		return fallback
	}
	if findingCount == 0 {
		return protocol.ReviewPass
	}
	return protocol.ReviewWarn
}

var jsonBlockRe = regexp.MustCompile("(?s)```(?:json)?\\s*(\\{.*?\\})\\s*```")

func extractJSON(raw string, dst any) error {
	raw = strings.TrimSpace(raw)
	if m := jsonBlockRe.FindStringSubmatch(raw); len(m) == 2 {
		if err := json.Unmarshal([]byte(m[1]), dst); err == nil {
			return nil
		}
	}
	start := strings.Index(raw, "{")
	end := strings.LastIndex(raw, "}")
	if start >= 0 && end > start {
		return json.Unmarshal([]byte(raw[start:end+1]), dst)
	}
	return fmt.Errorf("CLI 输出中未找到有效 JSON 对象")
}

func truncateDiff(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "\n... [diff 已截断]"
}

func mockSelfReview(snap protocol.ChangeSnapshot) *SelfReviewResult {
	var findings []protocol.Finding
	if strings.Contains(snap.Diff, "TODO") || strings.Contains(snap.Diff, "FIXME") {
		findings = append(findings, protocol.Finding{
			Severity:   "low",
			Title:      "包含未清理的 TODO/FIXME 标记",
			Detail:     "本次改动中新增了 TODO/FIXME 注释，建议确认是否需要在合入前处理。",
			Suggestion: "检查并处理或补充跟踪单号。",
		})
	}
	if len(findings) == 0 {
		return &SelfReviewResult{
			Verdict: "PASS",
			Status:  protocol.ReviewPass,
			Summary: fmt.Sprintf("已审查 %d 个改动文件，未发现阻塞问题（mock）", len(snap.ChangedFiles)),
		}
	}
	return &SelfReviewResult{
		Verdict:   "WARN",
		Status:    protocol.ReviewWarn,
		Summary:   fmt.Sprintf("审查 %d 个文件，发现 %d 条建议（mock）", len(snap.ChangedFiles), len(findings)),
		Findings:  findings,
		FixPrompt: "请检查并清理本次提交中的 TODO/FIXME 项。",
	}
}

func mockSemanticCheck(incoming protocol.ChangeSnapshot, localFiles []string, localDiff string, textConflicts []protocol.TextConflict) *SemanticConflictResult {
	var findings []protocol.Finding
	removedFuncs := extractRemovedFuncNames(incoming.Diff)
	for _, fn := range removedFuncs {
		if strings.Contains(localDiff, fn+"(") {
			findings = append(findings, protocol.Finding{
				Severity:   "high",
				Title:      fmt.Sprintf("接口签名变更冲突: %s", fn),
				Detail:     fmt.Sprintf("同事 %s 修改或移除了函数 %s，而你本地改动仍在调用 %s(...)。", incoming.DisplayName, fn, fn),
				Suggestion: fmt.Sprintf("请与 %s 核对 %s 最新签名，并同步更新本地调用方。", incoming.DisplayName, fn),
			})
		}
	}
	if len(findings) > 0 {
		return &SemanticConflictResult{
			HasConflict: true,
			Summary:     fmt.Sprintf("检测到 %d 处语义/接口冲突（%s）", len(findings), findings[0].Title),
			Conflicts:   findings,
			FixPrompt:   fmt.Sprintf("同事 %s 修改了接口 %s，请结合对方改动更新我本地的调用方代码。", incoming.DisplayName, removedFuncs[0]),
		}
	}
	if len(textConflicts) > 0 {
		return &SemanticConflictResult{
			HasConflict: false,
			Summary:     fmt.Sprintf("存在 %d 处文本合并冲突，未发现额外跨文件接口语义冲突", len(textConflicts)),
		}
	}
	return &SemanticConflictResult{
		HasConflict: false,
		Summary:     "未发现语义/接口冲突",
	}
}

var removedFuncRe = regexp.MustCompile(`(?m)^-\s*(?:func|function|def|export\s+function)\s+([A-Za-z_][A-Za-z0-9_]*)\s*\(`)

func extractRemovedFuncNames(diff string) []string {
	matches := removedFuncRe.FindAllStringSubmatch(diff, -1)
	seen := make(map[string]bool)
	var names []string
	for _, m := range matches {
		if len(m) == 2 && !seen[m[1]] {
			seen[m[1]] = true
			names = append(names, m[1])
		}
	}
	return names
}
