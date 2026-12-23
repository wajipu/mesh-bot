package yunxiao

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Config holds optional overrides for invoking local `aliyun devops` CLI.
type Config struct {
	Enabled        bool     `json:"enabled"`
	AliyunBin      string   `json:"aliyun_bin,omitempty"`
	OrganizationID string   `json:"organization_id,omitempty"`
	SpaceID        string   `json:"space_id,omitempty"`
	ScanRoots      []string `json:"scan_roots,omitempty"`
}

// DefaultConfig returns sensible defaults with common local code directories for repo matching.
func DefaultConfig() Config {
	home, _ := os.UserHomeDir()
	var roots []string
	if home != "" {
		for _, sub := range []string{
			filepath.Join("Documents", "company_project"),
			filepath.Join("Documents", "project"),
			"Documents",
			"projects",
			"code",
			"workspace",
		} {
			p := filepath.Join(home, sub)
			if st, err := os.Stat(p); err == nil && st.IsDir() {
				roots = append(roots, p)
			}
		}
	}
	return Config{
		Enabled:   true,
		ScanRoots: roots,
	}
}

// Organization represents a Yunxiao organization.
type Organization struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

// Repository represents a Yunxiao Codeup repository.
type Repository struct {
	ID                int64  `json:"id"`
	Name              string `json:"name"`
	Path              string `json:"path"`
	PathWithNamespace string `json:"pathWithNamespace"`
	Description       string `json:"description"`
	SSHURLToRepo      string `json:"sshUrlToRepo"`
	HTTPURLToRepo     string `json:"httpUrlToRepo"`
	WebURL            string `json:"webUrl"`
	LastActivityAt    string `json:"lastActivityAt"`
	Archived          bool   `json:"archived"`

	// Enriched locally by MatchLocalRepos
	LocalPath string `json:"local_path,omitempty"`
}

// CommitInfo represents a commit summary returned by Yunxiao Codeup.
type CommitInfo struct {
	ID            string `json:"id"`
	ShortID       string `json:"shortId"`
	Title         string `json:"title"`
	Message       string `json:"message"`
	AuthorName    string `json:"authorName"`
	AuthorEmail   string `json:"authorEmail"`
	CommittedDate string `json:"committedDate"`
	WebURL        string `json:"webUrl"`
}

// Branch represents a Yunxiao Codeup branch with its latest commit.
type Branch struct {
	Name          string     `json:"name"`
	DefaultBranch bool       `json:"defaultBranch"`
	Protected     bool       `json:"protected"`
	WebURL        string     `json:"webUrl"`
	Commit        CommitInfo `json:"commit"`
}

// ProjexProject represents a Yunxiao Projex project space.
type ProjexProject struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	CustomCode string `json:"customCode"`
}

// WorkItem represents a Yunxiao Projex issue (Req / Task / Bug).
type WorkItem struct {
	ID           string `json:"id"`
	SerialNumber string `json:"serialNumber"`
	Subject      string `json:"subject"`
	CategoryID   string `json:"categoryId"` // Req, Task, Bug
	AssignedTo   struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"assignedTo"`
	Status struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		DisplayName string `json:"displayName"`
	} `json:"status"`
	WorkitemType struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"workitemType"`
	Space struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"space"`
	WebURL string `json:"web_url,omitempty"`
}

// Client invokes the local `aliyun devops` CLI to query Yunxiao Codeup & Projex.
type Client struct {
	mu      sync.Mutex
	cfg     Config
	orgID   string
	spaceID string
}

// NewClient creates a Yunxiao CLI client.
func NewClient(cfg Config) *Client {
	return &Client{
		cfg:     cfg,
		orgID:   strings.TrimSpace(cfg.OrganizationID),
		spaceID: strings.TrimSpace(cfg.SpaceID),
	}
}

// Available reports whether `aliyun` binary can be found on this machine.
func (c *Client) Available() bool {
	return c.resolveBin() != ""
}

// OrganizationID returns the configured or auto-discovered Yunxiao organization ID.
func (c *Client) OrganizationID(ctx context.Context) (string, error) {
	c.mu.Lock()
	if c.orgID != "" {
		id := c.orgID
		c.mu.Unlock()
		return id, nil
	}
	c.mu.Unlock()

	orgs, err := c.ListOrganizations(ctx)
	if err != nil {
		return "", err
	}
	if len(orgs) == 0 {
		return "", fmt.Errorf("当前 aliyun CLI 账号下未查到任何云效组织")
	}
	c.mu.Lock()
	c.orgID = orgs[0].ID
	c.mu.Unlock()
	return orgs[0].ID, nil
}

// ListOrganizations queries `aliyun devops base-list-organizations`.
func (c *Client) ListOrganizations(ctx context.Context) ([]Organization, error) {
	out, err := c.run(ctx, "devops", "base-list-organizations")
	if err != nil {
		return nil, err
	}
	var orgs []Organization
	if err := json.Unmarshal(out, &orgs); err != nil {
		return nil, fmt.Errorf("解析云效组织列表失败: %w", err)
	}
	return orgs, nil
}

// ListRepositories queries active Yunxiao Codeup repositories sorted by latest activity,
// and enriches each repo with LocalPath if a matching clone exists in ScanRoots.
func (c *Client) ListRepositories(ctx context.Context, search string, perPage int) ([]Repository, error) {
	orgID, err := c.OrganizationID(ctx)
	if err != nil {
		return nil, err
	}
	if perPage <= 0 || perPage > 100 {
		perPage = 30
	}
	args := []string{
		"devops", "codeup-list-repositories",
		"--organization-id", orgID,
		"--archived", "false",
		"--order-by", "last_activity_at",
		"--sort", "desc",
		"--per-page", strconv.Itoa(perPage),
	}
	if strings.TrimSpace(search) != "" {
		args = append(args, "--search", strings.TrimSpace(search))
	}
	out, err := c.run(ctx, args...)
	if err != nil {
		return nil, err
	}
	var repos []Repository
	if err := json.Unmarshal(out, &repos); err != nil {
		return nil, fmt.Errorf("解析云效仓库列表失败: %w", err)
	}

	// Match local cloned paths and prioritize already-cloned local repos first
	localIndex := scanLocalRemotes(c.cfg.ScanRoots)
	var matched, unmatched []Repository
	for i := range repos {
		if p, ok := matchRepoLocalPath(repos[i], localIndex); ok {
			repos[i].LocalPath = p
			matched = append(matched, repos[i])
		} else {
			unmatched = append(unmatched, repos[i])
		}
	}
	return append(matched, unmatched...), nil
}

// ListBranches queries the most recently updated branches of a Yunxiao repository.
func (c *Client) ListBranches(ctx context.Context, repoID int64, perPage int) ([]Branch, error) {
	orgID, err := c.OrganizationID(ctx)
	if err != nil {
		return nil, err
	}
	if perPage <= 0 || perPage > 50 {
		perPage = 10
	}
	out, err := c.run(ctx,
		"devops", "codeup-list-branches",
		"--organization-id", orgID,
		"--repository-id", strconv.FormatInt(repoID, 10),
		"--sort", "updated_desc",
		"--per-page", strconv.Itoa(perPage),
	)
	if err != nil {
		return nil, err
	}
	var branches []Branch
	if err := json.Unmarshal(out, &branches); err != nil {
		return nil, fmt.Errorf("解析云效分支列表失败: %w", err)
	}
	return branches, nil
}

// ListCommits queries recent commits on a specific branch of a Yunxiao repository.
func (c *Client) ListCommits(ctx context.Context, repoID int64, refName string, perPage int) ([]CommitInfo, error) {
	orgID, err := c.OrganizationID(ctx)
	if err != nil {
		return nil, err
	}
	if perPage <= 0 || perPage > 30 {
		perPage = 10
	}
	if strings.TrimSpace(refName) == "" {
		refName = "master"
	}
	out, err := c.run(ctx,
		"devops", "codeup-list-commits",
		"--organization-id", orgID,
		"--repository-id", strconv.FormatInt(repoID, 10),
		"--ref-name", refName,
		"--per-page", strconv.Itoa(perPage),
	)
	if err != nil {
		return nil, err
	}
	var commits []CommitInfo
	if err := json.Unmarshal(out, &commits); err != nil {
		return nil, fmt.Errorf("解析云效提交列表失败: %w", err)
	}
	return commits, nil
}

// DefaultSpaceID returns the configured or auto-discovered Yunxiao Projex space ID.
func (c *Client) DefaultSpaceID(ctx context.Context) (string, error) {
	c.mu.Lock()
	if c.spaceID != "" {
		id := c.spaceID
		c.mu.Unlock()
		return id, nil
	}
	c.mu.Unlock()

	orgID, err := c.OrganizationID(ctx)
	if err != nil {
		return "", err
	}
	out, err := c.run(ctx, "devops", "projex-search-projects", "--organization-id", orgID, "--per-page", "10")
	if err != nil {
		return "", err
	}
	var projects []ProjexProject
	if err := json.Unmarshal(out, &projects); err != nil {
		return "", fmt.Errorf("解析云效项目空间失败: %w", err)
	}
	if len(projects) == 0 {
		return "", fmt.Errorf("未查到任何云效 Projex 项目空间")
	}
	c.mu.Lock()
	c.spaceID = projects[0].ID
	c.mu.Unlock()
	return projects[0].ID, nil
}

// SearchWorkItems queries Yunxiao Projex issues (Req / Task / Bug) in the default space.
func (c *Client) SearchWorkItems(ctx context.Context, keyword string, perPage int) ([]WorkItem, error) {
	orgID, err := c.OrganizationID(ctx)
	if err != nil {
		return nil, err
	}
	spaceID, err := c.DefaultSpaceID(ctx)
	if err != nil {
		return nil, err
	}
	if perPage <= 0 || perPage > 50 {
		perPage = 20
	}
	args := []string{
		"devops", "projex-search-workitems",
		"--organization-id", orgID,
		"--space-id", spaceID,
		"--category", "Req,Task,Bug",
		"--per-page", strconv.Itoa(perPage),
	}
	if kw := strings.TrimSpace(keyword); kw != "" {
		cond := map[string]any{
			"conditionGroups": [][]map[string]any{
				{
					{
						"fieldIdentifier": "subject",
						"operator":        "CONTAINS",
						"value":           []string{kw},
						"toValue":         nil,
						"className":       "string",
						"format":          "input",
					},
				},
			},
		}
		if b, err := json.Marshal(cond); err == nil {
			args = append(args, "--conditions", string(b))
		}
	}
	out, err := c.run(ctx, args...)
	if err != nil {
		return nil, err
	}
	var items []WorkItem
	if err := json.Unmarshal(out, &items); err != nil {
		return nil, fmt.Errorf("解析云效工作项失败: %w", err)
	}
	for i := range items {
		sp := items[i].Space.ID
		if sp == "" {
			sp = spaceID
		}
		items[i].WebURL = fmt.Sprintf("https://devops.aliyun.com/projex/project/%s/workitem/%s", sp, items[i].ID)
	}
	return items, nil
}

var issueKeyRe = regexp.MustCompile(`\b([A-Z]{2,8}-\d+)\b`)

// ExtractIssueKey extracts a Yunxiao work item key like "UVUN-1898" from branch name or commit message.
func ExtractIssueKey(texts ...string) string {
	for _, t := range texts {
		if m := issueKeyRe.FindStringSubmatch(strings.ToUpper(t)); len(m) == 2 {
			return m[1]
		}
	}
	return ""
}

func (c *Client) resolveBin() string {
	if custom := strings.TrimSpace(c.cfg.AliyunBin); custom != "" {
		if st, err := os.Stat(custom); err == nil && !st.IsDir() {
			return custom
		}
	}
	if p, err := exec.LookPath("aliyun"); err == nil {
		return p
	}
	for _, p := range []string{"/opt/homebrew/bin/aliyun", "/usr/local/bin/aliyun", "/usr/bin/aliyun"} {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

func (c *Client) run(ctx context.Context, args ...string) ([]byte, error) {
	bin := c.resolveBin()
	if bin == "" {
		return nil, fmt.Errorf("未找到 aliyun CLI（请先安装并配置 aliyun-cli-devops）")
	}
	runCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	cmd := exec.CommandContext(runCtx, bin, args...)
	home, _ := os.UserHomeDir()
	cmd.Env = append(os.Environ(),
		"PATH=/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:"+filepath.Join(home, ".local", "bin")+":"+os.Getenv("PATH"),
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		return nil, fmt.Errorf("aliyun %s 失败: %w (%s)", strings.Join(args[:minInt(2, len(args))], " "), err, msg)
	}
	raw := bytes.TrimSpace(stdout.Bytes())
	// Strip any leading non-JSON warning lines if aliyun prints notices
	if idx := bytes.IndexAny(raw, "[{"); idx > 0 {
		raw = raw[idx:]
	}
	return raw, nil
}

// scanLocalRemotes walks up to depth 3 under scanRoots and maps normalized origin URL -> local path.
func scanLocalRemotes(roots []string) map[string]string {
	index := make(map[string]string)
	visited := make(map[string]bool)
	for _, root := range roots {
		walkForGitRepos(root, 0, 3, visited, index)
	}
	return index
}

var skipScanDirs = map[string]bool{
	"node_modules": true,
	"vendor":       true,
	"build":        true,
	"dist":         true,
	"Pods":         true,
	"target":       true,
	"DerivedData":  true,
}

func walkForGitRepos(dir string, depth, maxDepth int, visited map[string]bool, index map[string]string) {
	if depth > maxDepth || visited[dir] {
		return
	}
	visited[dir] = true
	if depth > 0 && addIfGitRepo(dir, index) {
		return
	}
	if depth == maxDepth {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasPrefix(name, ".") || skipScanDirs[name] || strings.HasSuffix(name, ".app") || strings.HasSuffix(name, ".git") {
			continue
		}
		walkForGitRepos(filepath.Join(dir, name), depth+1, maxDepth, visited, index)
	}
}

func addIfGitRepo(dir string, index map[string]string) bool {
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		return false
	}
	cmd := exec.Command("git", "-C", dir, "remote", "get-url", "origin")
	out, err := cmd.Output()
	if err != nil {
		return true
	}
	norm := normalizeURL(string(out))
	if norm != "" {
		if _, exists := index[norm]; !exists {
			index[norm] = dir
		}
		// Secondary key for moved Yunxiao repos: codeup.aliyun.com/<orgID>/<repoPath>
		if shortKey := yunxiaoShortKey(norm); shortKey != "" {
			if _, exists := index[shortKey]; !exists {
				index[shortKey] = dir
			}
		}
	}
	return true
}

func matchRepoLocalPath(repo Repository, index map[string]string) (string, bool) {
	for _, u := range []string{repo.SSHURLToRepo, repo.HTTPURLToRepo, "codeup.aliyun.com/" + repo.PathWithNamespace} {
		norm := normalizeURL(u)
		if p, ok := index[norm]; ok {
			return p, true
		}
		if shortKey := yunxiaoShortKey(norm); shortKey != "" {
			if p, ok := index[shortKey]; ok {
				return p, true
			}
		}
	}
	return "", false
}

func yunxiaoShortKey(norm string) string {
	// e.g. codeup.aliyun.com/63043643cb9d006848793bd7/public/flutter/zservice -> yunxiao:63043643cb9d006848793bd7/zservice
	if !strings.HasPrefix(norm, "codeup.aliyun.com/") {
		return ""
	}
	parts := strings.Split(strings.TrimPrefix(norm, "codeup.aliyun.com/"), "/")
	if len(parts) < 2 {
		return ""
	}
	return "yunxiao:" + parts[0] + "/" + parts[len(parts)-1]
}

func normalizeURL(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimSuffix(s, ".git")
	if strings.HasPrefix(s, "git@") {
		s = strings.TrimPrefix(s, "git@")
		s = strings.Replace(s, ":", "/", 1)
	}
	for _, prefix := range []string{"https://", "http://", "ssh://git@", "ssh://"} {
		s = strings.TrimPrefix(s, prefix)
	}
	return strings.ToLower(strings.Trim(s, "/"))
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
