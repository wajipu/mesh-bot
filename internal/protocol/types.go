package protocol

import "time"

// CommitSummary is a lightweight recent git commit entry shown on task cards.
type CommitSummary struct {
	ShortSHA  string `json:"short_sha"`
	Author    string `json:"author"`
	Message   string `json:"message"`
	Timestamp string `json:"timestamp,omitempty"`
}

// RepoSummary describes a peer's current working state in a repository.
type RepoSummary struct {
	RepoID        string          `json:"repo_id"`
	RepoName      string          `json:"repo_name"`
	Branch        string          `json:"branch"`
	HeadCommit    string          `json:"head_commit"`
	BaseCommit    string          `json:"base_commit"`
	IsDirty       bool            `json:"is_dirty"`
	ChangedFiles  []string        `json:"changed_files,omitempty"`
	RecentCommits []CommitSummary `json:"recent_commits,omitempty"`
	UpdatedAt     time.Time       `json:"updated_at"`
}

// PeerInfo represents an online or recently seen colleague node.
type PeerInfo struct {
	PeerID      string        `json:"peer_id"`
	DisplayName string        `json:"display_name"`
	Hostname    string        `json:"hostname"`
	AIProvider  string        `json:"ai_provider,omitempty"`
	Online      bool          `json:"online"`
	LastSeen    time.Time     `json:"last_seen"`
	Repos       []RepoSummary `json:"repos"`
}

// ChangeSnapshot is broadcast when a peer commits or has meaningful WIP changes.
type ChangeSnapshot struct {
	SnapshotID    string    `json:"snapshot_id"`
	PeerID        string    `json:"peer_id"`
	DisplayName   string    `json:"display_name"`
	RepoID        string    `json:"repo_id"`
	RepoName      string    `json:"repo_name"`
	Branch        string    `json:"branch"`
	BaseCommit    string    `json:"base_commit"`
	HeadCommit    string    `json:"head_commit"`
	IsWIP         bool      `json:"is_wip"`
	CommitMessage string          `json:"commit_message"`
	AgentSession  string          `json:"agent_session,omitempty"` // e.g. agy:<id>, claude:<id>, codex:<id>
	ChangedFiles  []string        `json:"changed_files"`
	RecentCommits []CommitSummary `json:"recent_commits,omitempty"`
	Diff          string          `json:"diff"`
	TeamContext   string          `json:"team_context,omitempty"`
	Fingerprint   string    `json:"fingerprint"`
	CreatedAt     time.Time `json:"created_at"`
}

// Finding represents a single code review or semantic conflict finding.
type Finding struct {
	Severity   string `json:"severity"` // high, medium, low, info
	File       string `json:"file,omitempty"`
	Line       int    `json:"line,omitempty"`
	Title      string `json:"title"`
	Detail     string `json:"detail"`
	Suggestion string `json:"suggestion,omitempty"`
}

// ReviewStatus enumerates review verdicts aligned with koklam-pr-bot.
type ReviewStatus string

const (
	ReviewRunning       ReviewStatus = "running"
	ReviewPass          ReviewStatus = "pass"
	ReviewWarn          ReviewStatus = "warn"
	ReviewIssues        ReviewStatus = "issues"         // CHANGES_REQUESTED
	ReviewNeedsDecision ReviewStatus = "needs_decision" // NEEDS_DECISION
	ReviewError         ReviewStatus = "error"
)

// LinkedIssue represents a Yunxiao Projex work item (Req / Task / Bug) attached to a task card.
type LinkedIssue struct {
	SerialNumber string `json:"serial_number"`
	Subject      string `json:"subject,omitempty"`
	WebURL       string `json:"web_url,omitempty"`
	Status       string `json:"status,omitempty"`
	Type         string `json:"type,omitempty"`
	Assignee     string `json:"assignee,omitempty"`
}

// ReviewReport is produced by the committer's own Bot (self-review).
type ReviewReport struct {
	ReportID      string          `json:"report_id"`
	SnapshotID    string          `json:"snapshot_id"`
	PeerID        string          `json:"peer_id"`
	DisplayName   string          `json:"display_name"`
	RepoID        string          `json:"repo_id"`
	RepoName      string          `json:"repo_name"`
	Branch        string          `json:"branch"`
	HeadCommit    string          `json:"head_commit"`
	IsWIP         bool            `json:"is_wip"`
	AgentSession  string          `json:"agent_session,omitempty"`
	LinkedIssue   *LinkedIssue    `json:"linked_issue,omitempty"`
	RecentCommits []CommitSummary `json:"recent_commits,omitempty"`
	Status        ReviewStatus    `json:"status"`
	Stage        string       `json:"stage,omitempty"`
	LiveLines    []string     `json:"live_lines,omitempty"`
	Summary      string       `json:"summary"`
	Findings     []Finding    `json:"findings,omitempty"`
	FixPrompt    string       `json:"fix_prompt,omitempty"`
	Provider     string       `json:"provider"`
	DurationMs   int64        `json:"duration_ms"`
	CreatedAt    time.Time    `json:"created_at"`
}

// TextConflict describes a file-level textual merge conflict detected without touching working trees.
type TextConflict struct {
	File    string `json:"file"`
	Reason  string `json:"reason"`
	Excerpt string `json:"excerpt,omitempty"`
}

// ConflictStatus enumerates cross-peer conflict outcomes.
type ConflictStatus string

const (
	ConflictRunning  ConflictStatus = "running"
	ConflictClean    ConflictStatus = "clean"
	ConflictText     ConflictStatus = "text_conflict"
	ConflictSemantic ConflictStatus = "semantic_conflict"
	ConflictBoth     ConflictStatus = "both"
	ConflictError    ConflictStatus = "error"
)

// ConflictReport is produced by a peer's Guard Bot (e.g. B's Bot checking A's commit against B's local code).
type ConflictReport struct {
	ReportID          string         `json:"report_id"`
	SourcePeerID      string         `json:"source_peer_id"`
	SourceName        string         `json:"source_name"`
	SourceBranch      string         `json:"source_branch"`
	SourceSnapshotID  string         `json:"source_snapshot_id"`
	TargetPeerID      string         `json:"target_peer_id"`
	TargetName        string         `json:"target_name"`
	TargetBranch      string         `json:"target_branch"`
	CheckerPeerID     string         `json:"checker_peer_id"`
	OfflineFallback   bool           `json:"offline_fallback,omitempty"`
	RepoID            string         `json:"repo_id"`
	RepoName          string         `json:"repo_name"`
	Status            ConflictStatus `json:"status"`
	Stage             string         `json:"stage,omitempty"`
	LiveLines         []string       `json:"live_lines,omitempty"`
	Summary           string         `json:"summary"`
	TextConflicts     []TextConflict `json:"text_conflicts,omitempty"`
	SemanticConflicts []Finding      `json:"semantic_conflicts,omitempty"`
	FixPrompt         string         `json:"fix_prompt,omitempty"`
	Provider          string         `json:"provider,omitempty"`
	FeishuNotified    bool           `json:"feishu_notified,omitempty"`
	DurationMs        int64          `json:"duration_ms"`
	CreatedAt         time.Time      `json:"created_at"`
}

// HubEventType identifies SSE event kinds sent by Hub and local Agent API.
type HubEventType string

const (
	EventStateSync         HubEventType = "state_sync"
	EventPeerUpdate        HubEventType = "peer_update"
	EventSnapshotBroadcast HubEventType = "snapshot_broadcast"
	EventReviewReport      HubEventType = "review_report"
	EventConflictReport    HubEventType = "conflict_report"
	EventRecheckRequest    HubEventType = "recheck_request"
	EventTeamSettings      HubEventType = "team_settings"
	EventThreadMessage     HubEventType = "thread_message"
	EventNotification      HubEventType = "notification"
)

// ThreadMessage represents a live Feishu group/thread message captured by the Hub listener,
// linked to a Yunxiao task card and carrying resolved @mentions.
type ThreadMessage struct {
	MessageID  string    `json:"message_id"`
	ChatID     string    `json:"chat_id,omitempty"`
	RootID     string    `json:"root_id,omitempty"`
	ParentID   string    `json:"parent_id,omitempty"`
	IssueKey   string    `json:"issue_key,omitempty"`
	SenderID   string    `json:"sender_id,omitempty"`
	SenderName string    `json:"sender_name,omitempty"`
	SenderType string    `json:"sender_type,omitempty"`
	Mentions   []string  `json:"mentions,omitempty"`
	Text       string    `json:"text"`
	CreatedAt  time.Time `json:"created_at"`
}

// TeamSettings holds non-secret shared team settings pushed by the Hub to all connected peers
// (e.g. active project stage filter "[汇付]", Feishu group chat_id, and task -> Feishu thread root_message_id).
type TeamSettings struct {
	StageFilter  string            `json:"stage_filter,omitempty"`
	FeishuChatID string            `json:"feishu_chat_id,omitempty"`
	StageChatMap map[string]string `json:"stage_chat_map,omitempty"` // project stage code (e.g. "[汇付]") -> Feishu group chat_id
	MinVersion   string            `json:"min_version,omitempty"`    // Hub-enforced minimum version; older Release clients auto-update immediately
	IssueThreads map[string]string `json:"issue_threads,omitempty"`  // serialNumber (e.g. UVUN-1901) -> Feishu root message_id (om_xxx)
}

// HubEvent is the envelope streamed over SSE.
type HubEvent struct {
	Type      HubEventType `json:"type"`
	Timestamp time.Time    `json:"timestamp"`
	Payload   any          `json:"payload"`
}

// HubState is the full state snapshot returned by Hub and local Agent API.
type HubState struct {
	HubURL       string           `json:"hub_url,omitempty"`
	Connected    bool             `json:"connected"`
	Paused       bool             `json:"paused"`
	TeamSettings *TeamSettings    `json:"team_settings,omitempty"`
	SelfPeer     *PeerInfo        `json:"self_peer,omitempty"`
	Peers          []PeerInfo       `json:"peers"`
	Reviews        []ReviewReport   `json:"reviews"`
	Conflicts      []ConflictReport `json:"conflicts"`
	ThreadMessages []ThreadMessage  `json:"thread_messages,omitempty"`
	Logs           []string         `json:"logs,omitempty"`
	UpdatedAt    time.Time        `json:"updated_at"`
}

// PublishSnapshotResponse returns offline peers' cached snapshots for fallback pre-check.
type PublishSnapshotResponse struct {
	NotifiedPeers    int              `json:"notified_peers"`
	OfflineSnapshots []ChangeSnapshot `json:"offline_snapshots,omitempty"`
}

// Notification is pushed to local UI (MyGo Menu Bar app) for native system alerts.
type Notification struct {
	ID        string    `json:"id"`
	Level     string    `json:"level"` // info, warn, error
	Title     string    `json:"title"`
	Subtitle  string    `json:"subtitle,omitempty"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"created_at"`
}
