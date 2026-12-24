package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"mesh-bot/internal/notify"
	"mesh-bot/internal/protocol"
)

const (
	maxStoredReviews   = 100
	maxStoredConflicts = 100
)

type sseClient struct {
	peerID string
	ch     chan protocol.HubEvent
}

// Hub is the lightweight LAN coordinator that tracks online peers, caches latest
// change snapshots for offline fallback, and relays events between developer bots.
type Hub struct {
	mu          sync.RWMutex
	peers       map[string]*protocol.PeerInfo
	snapshots   map[string]protocol.ChangeSnapshot // key: peerID + "|" + repoID
	reviews        []protocol.ReviewReport
	conflicts      []protocol.ConflictReport
	threadMessages []protocol.ThreadMessage
	subscribers    map[*sseClient]struct{}
	feishu           *notify.FeishuClient
	feishuCancel     context.CancelFunc
	notifiedIDs      map[string]bool
	conflictThreads  map[string]string    // canonical pairKey -> Feishu topic root message_id
	conflictLastSent map[string]time.Time // canonical pairKey -> last Feishu notification time
	reviewLastSent   map[string]time.Time // repo|peer|branch -> last needs_decision notification time
	teamSettings     protocol.TeamSettings

	server *http.Server
}

// New creates a new Hub instance.
func New() *Hub {
	return &Hub{
		peers:       make(map[string]*protocol.PeerInfo),
		snapshots:   make(map[string]protocol.ChangeSnapshot),
		subscribers:      make(map[*sseClient]struct{}),
		notifiedIDs:      make(map[string]bool),
		conflictThreads:  make(map[string]string),
		conflictLastSent: make(map[string]time.Time),
		reviewLastSent:   make(map[string]time.Time),
	}
}

// SetFeishu configures an optional Feishu bot (App long-connection or Webhook) for multi-person coordination.
func (h *Hub) SetFeishu(client *notify.FeishuClient) {
	h.mu.Lock()
	if h.feishuCancel != nil {
		h.feishuCancel()
		h.feishuCancel = nil
	}
	h.feishu = client
	if client != nil && client.HasAppCredentials() {
		wsCtx, cancel := context.WithCancel(context.Background())
		h.feishuCancel = cancel
		h.mu.Unlock()
		client.StartLongConnection(wsCtx, notify.BotCallbacks{
			GetStatusText:   h.formatStatusForFeishu,
			TriggerRecheck:  h.BroadcastAllSnapshots,
			ResolveConflict: h.ResolveConflict,
			ResolveDecision: h.ResolveDecision,
			OnGroupMessage:  h.RecordThreadMessage,
		})
		return
	}
	h.mu.Unlock()
}

// BroadcastAllSnapshots instructs all online MeshBot agents to freshly re-scan their
// local repositories (latest commits + WIP) and publish fresh snapshots for conflict checks.
func (h *Hub) BroadcastAllSnapshots() int {
	notified := h.broadcast(protocol.HubEvent{
		Type:      protocol.EventRecheckRequest,
		Timestamp: time.Now().UTC(),
		Payload:   map[string]any{"source": "hub"},
	}, "")
	return notified
}

// ResolveConflict marks a conflict report as resolved/clean after team confirmation in Feishu.
func (h *Hub) ResolveConflict(reportID, operator string) {
	h.mu.Lock()
	var updated *protocol.ConflictReport
	for i := range h.conflicts {
		if h.conflicts[i].ReportID == reportID {
			h.conflicts[i].Status = protocol.ConflictClean
			h.conflicts[i].Summary = "已在飞书群确认对齐：" + h.conflicts[i].Summary
			cp := h.conflicts[i]
			updated = &cp
			break
		}
	}
	h.mu.Unlock()
	if updated != nil {
		h.broadcast(protocol.HubEvent{
			Type:      protocol.EventConflictReport,
			Timestamp: time.Now().UTC(),
			Payload:   *updated,
		}, "")
	}
}

// ResolveDecision updates a NEEDS_DECISION review report after team approval/rejection in Feishu.
func (h *Hub) ResolveDecision(reportID, decision, operator string) {
	h.mu.Lock()
	var updated *protocol.ReviewReport
	for i := range h.reviews {
		if h.reviews[i].ReportID == reportID {
			if decision == "approved" {
				h.reviews[i].Status = protocol.ReviewPass
				h.reviews[i].Summary = "已拍板通过：" + h.reviews[i].Summary
			} else {
				h.reviews[i].Status = protocol.ReviewIssues
				h.reviews[i].Summary = "已退回修改：" + h.reviews[i].Summary
			}
			cp := h.reviews[i]
			updated = &cp
			break
		}
	}
	h.mu.Unlock()
	if updated != nil {
		h.broadcast(protocol.HubEvent{
			Type:      protocol.EventReviewReport,
			Timestamp: time.Now().UTC(),
			Payload:   *updated,
		}, "")
	}
}

func (h *Hub) formatStatusForFeishu() string {
	st := h.StateSnapshot()
	var b fmt.Stringer
	_ = b
	out := fmt.Sprintf("**在线队友**：%d 人\n", len(st.Peers))
	for _, p := range st.Peers {
		icon := "⚪"
		if p.Online {
			icon = "🟢"
		}
		repoDesc := "暂无监听项目"
		if len(p.Repos) > 0 {
			repoDesc = fmt.Sprintf("`%s @ %s`", p.Repos[0].RepoName, p.Repos[0].Branch)
		}
		out += fmt.Sprintf("- %s **%s**：%s\n", icon, p.DisplayName, repoDesc)
	}
	activeConflicts := 0
	for _, c := range st.Conflicts {
		if c.Status == protocol.ConflictText || c.Status == protocol.ConflictSemantic || c.Status == protocol.ConflictBoth {
			activeConflicts++
		}
	}
	out += fmt.Sprintf("\n**当前待处理冲突**：%d 项", activeConflicts)
	return out
}

// Handler returns the HTTP handler for the Hub (useful for httptest as well as production).
func (h *Hub) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", h.handleHealth)
	mux.HandleFunc("/api/v1/state", h.handleState)
	mux.HandleFunc("/api/v1/events", h.handleEvents)
	mux.HandleFunc("/api/v1/peers/heartbeat", h.handleHeartbeat)
	mux.HandleFunc("/api/v1/snapshots", h.handlePublishSnapshot)
	mux.HandleFunc("/api/v1/reviews", h.handlePublishReview)
	mux.HandleFunc("/api/v1/conflicts", h.handlePublishConflict)
	mux.HandleFunc("/api/v1/check-all", h.handleCheckAll)
	mux.HandleFunc("/api/v1/team-settings", h.handleTeamSettings)
	mux.HandleFunc("/api/v1/threads", h.handlePublishThread)
	return mux
}

// Start binds and serves the Hub on addr (e.g. ":19810").
func (h *Hub) Start(addr string) (string, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return "", err
	}
	h.server = &http.Server{
		Handler:           h.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		_ = h.server.Serve(ln)
	}()
	return ln.Addr().String(), nil
}

// Shutdown stops the Hub gracefully.
func (h *Hub) Shutdown(ctx context.Context) error {
	h.mu.Lock()
	if h.feishuCancel != nil {
		h.feishuCancel()
		h.feishuCancel = nil
	}
	h.mu.Unlock()
	if h.server == nil {
		return nil
	}
	return h.server.Shutdown(ctx)
}

var hubIssueKeyRe = regexp.MustCompile(`\b([A-Z]{2,8}-\d+)\b`)

func canonicalConflictPairKey(rep protocol.ConflictReport) string {
	a, b := rep.SourcePeerID, rep.TargetPeerID
	if a == "" {
		a = rep.SourceName
	}
	if b == "" {
		b = rep.TargetName
	}
	if a > b {
		a, b = b, a
	}
	return rep.RepoID + "|" + a + "|" + b
}

// RecordThreadMessage links an incoming Feishu group/thread message to its task card
// and broadcasts it to all connected peers.
func (h *Hub) RecordThreadMessage(tm protocol.ThreadMessage) {
	h.mu.Lock()
	if tm.MessageID != "" {
		for _, existing := range h.threadMessages {
			if existing.MessageID == tm.MessageID {
				h.mu.Unlock()
				return
			}
		}
	}
	if tm.IssueKey == "" && tm.RootID != "" {
		for issueKey, rootID := range h.teamSettings.IssueThreads {
			if rootID == tm.RootID {
				tm.IssueKey = issueKey
				break
			}
		}
	}
	if tm.IssueKey == "" && (tm.RootID != "" || tm.ParentID != "") {
		for _, prev := range h.threadMessages {
			if prev.IssueKey == "" {
				continue
			}
			if (tm.RootID != "" && (prev.MessageID == tm.RootID || prev.RootID == tm.RootID)) ||
				(tm.ParentID != "" && prev.MessageID == tm.ParentID) {
				tm.IssueKey = prev.IssueKey
				break
			}
		}
	}
	if tm.IssueKey == "" {
		if m := hubIssueKeyRe.FindStringSubmatch(strings.ToUpper(tm.Text)); len(m) == 2 {
			tm.IssueKey = m[1]
		}
	}
	if tm.SenderName == "" && tm.SenderID != "" {
		for _, prev := range h.threadMessages {
			if prev.SenderID == tm.SenderID && prev.SenderName != "" {
				tm.SenderName = prev.SenderName
				break
			}
		}
	}
	if tm.CreatedAt.IsZero() {
		tm.CreatedAt = time.Now().UTC()
	}
	h.threadMessages = append([]protocol.ThreadMessage{tm}, h.threadMessages...)
	if len(h.threadMessages) > 200 {
		h.threadMessages = h.threadMessages[:200]
	}
	h.mu.Unlock()

	h.broadcast(protocol.HubEvent{
		Type:      protocol.EventThreadMessage,
		Timestamp: time.Now().UTC(),
		Payload:   tm,
	}, "")
}

// SetTeamSettings updates shared non-secret team settings (stage_filter, feishu_chat_id, issue_threads)
// and broadcasts them to all connected peers.
func (h *Hub) SetTeamSettings(ts protocol.TeamSettings) {
	h.mu.Lock()
	if ts.StageFilter != "" {
		h.teamSettings.StageFilter = ts.StageFilter
	}
	if ts.FeishuChatID != "" {
		h.teamSettings.FeishuChatID = ts.FeishuChatID
	}
	if ts.MinVersion != "" {
		h.teamSettings.MinVersion = ts.MinVersion
	}
	if len(ts.StageChatMap) > 0 {
		if h.teamSettings.StageChatMap == nil {
			h.teamSettings.StageChatMap = make(map[string]string)
		}
		for k, v := range ts.StageChatMap {
			if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
				h.teamSettings.StageChatMap[strings.TrimSpace(k)] = strings.TrimSpace(v)
			}
		}
	}
	if len(ts.IssueThreads) > 0 {
		if h.teamSettings.IssueThreads == nil {
			h.teamSettings.IssueThreads = make(map[string]string)
		}
		for k, v := range ts.IssueThreads {
			if k != "" && v != "" {
				h.teamSettings.IssueThreads[k] = v
			}
		}
	}
	cp := protocol.TeamSettings{
		StageFilter:  h.teamSettings.StageFilter,
		FeishuChatID: h.teamSettings.FeishuChatID,
		MinVersion:   h.teamSettings.MinVersion,
	}
	if len(h.teamSettings.IssueThreads) > 0 {
		cp.IssueThreads = make(map[string]string, len(h.teamSettings.IssueThreads))
		for k, v := range h.teamSettings.IssueThreads {
			cp.IssueThreads[k] = v
		}
	}
	h.mu.Unlock()

	h.broadcast(protocol.HubEvent{
		Type:      protocol.EventTeamSettings,
		Timestamp: time.Now().UTC(),
		Payload:   cp,
	}, "")
}

func (h *Hub) handleTeamSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		h.mu.RLock()
		cp := h.teamSettings
		h.mu.RUnlock()
		writeJSON(w, http.StatusOK, cp)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var ts protocol.TeamSettings
	if err := json.NewDecoder(r.Body).Decode(&ts); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	h.SetTeamSettings(ts)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Hub) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"time": time.Now().UTC(),
	})
}

func (h *Hub) handleState(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, h.StateSnapshot())
}

// StateSnapshot returns a copy of the current HubState.
func (h *Hub) StateSnapshot() protocol.HubState {
	h.mu.RLock()
	defer h.mu.RUnlock()

	peers := make([]protocol.PeerInfo, 0, len(h.peers))
	for _, p := range h.peers {
		peers = append(peers, *p)
	}
	sort.Slice(peers, func(i, j int) bool {
		if peers[i].Online != peers[j].Online {
			return peers[i].Online
		}
		return peers[i].DisplayName < peers[j].DisplayName
	})

	reviews := append([]protocol.ReviewReport(nil), h.reviews...)
	conflicts := append([]protocol.ConflictReport(nil), h.conflicts...)
	threads := append([]protocol.ThreadMessage(nil), h.threadMessages...)
	var ts *protocol.TeamSettings
	if h.teamSettings.StageFilter != "" || h.teamSettings.FeishuChatID != "" || h.teamSettings.MinVersion != "" || len(h.teamSettings.IssueThreads) > 0 {
		cp := protocol.TeamSettings{
			StageFilter:  h.teamSettings.StageFilter,
			FeishuChatID: h.teamSettings.FeishuChatID,
			MinVersion:   h.teamSettings.MinVersion,
		}
		if len(h.teamSettings.IssueThreads) > 0 {
			cp.IssueThreads = make(map[string]string, len(h.teamSettings.IssueThreads))
			for k, v := range h.teamSettings.IssueThreads {
				cp.IssueThreads[k] = v
			}
		}
		ts = &cp
	}

	return protocol.HubState{
		Connected:      true,
		TeamSettings:   ts,
		Peers:          peers,
		Reviews:        reviews,
		Conflicts:      conflicts,
		ThreadMessages: threads,
		UpdatedAt:      time.Now().UTC(),
	}
}

func (h *Hub) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	peerID := r.URL.Query().Get("peer_id")

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	client := &sseClient{
		peerID: peerID,
		ch:     make(chan protocol.HubEvent, 64),
	}

	h.mu.Lock()
	h.subscribers[client] = struct{}{}
	if peerID != "" {
		if p, exists := h.peers[peerID]; exists {
			p.Online = true
			p.LastSeen = time.Now().UTC()
		}
	}
	h.mu.Unlock()

	// Send initial full state sync
	_ = writeSSE(w, protocol.HubEvent{
		Type:      protocol.EventStateSync,
		Timestamp: time.Now().UTC(),
		Payload:   h.StateSnapshot(),
	})
	flusher.Flush()

	if peerID != "" {
		h.broadcast(protocol.HubEvent{
			Type:      protocol.EventPeerUpdate,
			Timestamp: time.Now().UTC(),
			Payload:   h.StateSnapshot().Peers,
		}, "")
	}

	defer func() {
		h.mu.Lock()
		delete(h.subscribers, client)
		if peerID != "" {
			// Only mark offline if no other active SSE connection exists for this peerID
			stillOnline := false
			for sub := range h.subscribers {
				if sub.peerID == peerID {
					stillOnline = true
					break
				}
			}
			if !stillOnline {
				if p, exists := h.peers[peerID]; exists {
					p.Online = false
					p.LastSeen = time.Now().UTC()
				}
			}
		}
		h.mu.Unlock()

		if peerID != "" {
			h.broadcast(protocol.HubEvent{
				Type:      protocol.EventPeerUpdate,
				Timestamp: time.Now().UTC(),
				Payload:   h.StateSnapshot().Peers,
			}, "")
		}
	}()

	keepalive := time.NewTicker(20 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-keepalive.C:
			_, _ = fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		case evt := <-client.ch:
			if err := writeSSE(w, evt); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (h *Hub) handleHeartbeat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var info protocol.PeerInfo
	if err := json.NewDecoder(r.Body).Decode(&info); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if info.PeerID == "" {
		http.Error(w, "peer_id required", http.StatusBadRequest)
		return
	}
	info.Online = true
	info.LastSeen = time.Now().UTC()

	h.mu.Lock()
	h.peers[info.PeerID] = &info
	h.mu.Unlock()

	h.broadcast(protocol.HubEvent{
		Type:      protocol.EventPeerUpdate,
		Timestamp: time.Now().UTC(),
		Payload:   h.StateSnapshot().Peers,
	}, "")

	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Hub) handlePublishSnapshot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var snap protocol.ChangeSnapshot
	if err := json.NewDecoder(r.Body).Decode(&snap); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if snap.PeerID == "" || snap.RepoID == "" {
		http.Error(w, "peer_id and repo_id required", http.StatusBadRequest)
		return
	}
	if snap.CreatedAt.IsZero() {
		snap.CreatedAt = time.Now().UTC()
	}

	h.mu.Lock()
	key := snap.PeerID + "|" + snap.RepoID
	h.snapshots[key] = snap

	// Collect offline peers' cached snapshots on the same repo for fallback pre-check
	var offlineSnaps []protocol.ChangeSnapshot
	for _, cached := range h.snapshots {
		if cached.PeerID == snap.PeerID || cached.RepoID != snap.RepoID {
			continue
		}
		p, ok := h.peers[cached.PeerID]
		if !ok || !p.Online {
			offlineSnaps = append(offlineSnaps, cached)
		}
	}
	h.mu.Unlock()

	notified := h.broadcast(protocol.HubEvent{
		Type:      protocol.EventSnapshotBroadcast,
		Timestamp: time.Now().UTC(),
		Payload:   snap,
	}, snap.PeerID)

	writeJSON(w, http.StatusOK, protocol.PublishSnapshotResponse{
		NotifiedPeers:    notified,
		OfflineSnapshots: offlineSnaps,
	})
}

func (h *Hub) handlePublishReview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var rep protocol.ReviewReport
	if err := json.NewDecoder(r.Body).Decode(&rep); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if rep.CreatedAt.IsZero() {
		rep.CreatedAt = time.Now().UTC()
	}

	h.mu.Lock()
	updated := false
	for i := range h.reviews {
		if h.reviews[i].ReportID == rep.ReportID {
			h.reviews[i] = rep
			updated = true
			break
		}
	}
	if !updated {
		h.reviews = append([]protocol.ReviewReport{rep}, h.reviews...)
		if len(h.reviews) > maxStoredReviews {
			h.reviews = h.reviews[:maxStoredReviews]
		}
	}
	fc := h.feishu
	revKey := rep.RepoID + "|" + rep.PeerID + "|" + rep.Branch
	shouldNotify := false
	if fc != nil && fc.ShouldNotifyReview(rep) && !h.notifiedIDs[rep.ReportID] {
		if time.Since(h.reviewLastSent[revKey]) >= 30*time.Minute {
			h.notifiedIDs[rep.ReportID] = true
			h.reviewLastSent[revKey] = time.Now()
			shouldNotify = true
		}
	}
	h.mu.Unlock()

	if shouldNotify {
		go func(r protocol.ReviewReport) {
			if err := fc.SendNeedsDecisionCard(context.Background(), r); err != nil {
				log.Printf("[hub] feishu notify review failed: %v", err)
			}
		}(rep)
	}

	h.broadcast(protocol.HubEvent{
		Type:      protocol.EventReviewReport,
		Timestamp: time.Now().UTC(),
		Payload:   rep,
	}, "")

	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Hub) handlePublishConflict(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var rep protocol.ConflictReport
	if err := json.NewDecoder(r.Body).Decode(&rep); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if rep.CreatedAt.IsZero() {
		rep.CreatedAt = time.Now().UTC()
	}

	h.mu.Lock()
	updated := false
	for i := range h.conflicts {
		if h.conflicts[i].ReportID == rep.ReportID {
			h.conflicts[i] = rep
			updated = true
			break
		}
	}
	if !updated {
		h.conflicts = append([]protocol.ConflictReport{rep}, h.conflicts...)
		if len(h.conflicts) > maxStoredConflicts {
			h.conflicts = h.conflicts[:maxStoredConflicts]
		}
	}
	fc := h.feishu
	pairKey := canonicalConflictPairKey(rep)
	existingThread := h.conflictThreads[pairKey]
	shouldNotify := false
	// Drop legacy pre-v0.1.19 same-branch massive false-positive floods from outdated clients.
	// Also skip Hub-side send if the detecting peer already sent via their own personal lark-cli (FeishuNotified),
	// OR if Hub's FeishuClient is in personal lark-cli mode (never hijack the Hub host's personal CLI for other peers' conflicts!).
	isLegacySameBranchFlood := rep.SourceBranch != "" && rep.SourceBranch == rep.TargetBranch && len(rep.TextConflicts) > 20
	if !rep.FeishuNotified && !isLegacySameBranchFlood && fc != nil && !fc.IsPersonalLarkCLIMode() && fc.ShouldNotifyConflict(rep) && !h.notifiedIDs[rep.ReportID] {
		lastSent := h.conflictLastSent[pairKey]
		// Strict anti-spam: at most 1 Feishu alert per (repo, peer pair) every 30 minutes,
		// and subsequent alerts ALWAYS reply inside the existing topic thread (never spam new topics).
		if lastSent.IsZero() || time.Since(lastSent) >= 30*time.Minute {
			h.notifiedIDs[rep.ReportID] = true
			h.conflictLastSent[pairKey] = time.Now()
			shouldNotify = true
		}
	}
	h.mu.Unlock()

	if shouldNotify {
		go func(c protocol.ConflictReport, pk, tid string) {
			rootID, err := fc.SendConflictCard(context.Background(), c, tid)
			if err != nil {
				log.Printf("[hub] feishu notify conflict failed: %v", err)
				return
			}
			if rootID != "" && tid == "" {
				h.mu.Lock()
				h.conflictThreads[pk] = rootID
				h.mu.Unlock()
			}
		}(rep, pairKey, existingThread)
	}

	h.broadcast(protocol.HubEvent{
		Type:      protocol.EventConflictReport,
		Timestamp: time.Now().UTC(),
		Payload:   rep,
	}, "")

	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Hub) handleCheckAll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	notified := h.BroadcastAllSnapshots()
	writeJSON(w, http.StatusOK, map[string]any{"notified_peers": notified})
}

func (h *Hub) handlePublishThread(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var tm protocol.ThreadMessage
	if err := json.NewDecoder(r.Body).Decode(&tm); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	h.RecordThreadMessage(tm)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Hub) broadcast(evt protocol.HubEvent, excludePeerID string) int {
	h.mu.RLock()
	defer h.mu.RUnlock()

	count := 0
	for sub := range h.subscribers {
		if excludePeerID != "" && sub.peerID == excludePeerID {
			continue
		}
		select {
		case sub.ch <- evt:
			count++
		default:
			// Drop if slow consumer; client can always re-sync via /api/v1/state
		}
	}
	return count
}

func writeSSE(w http.ResponseWriter, evt protocol.HubEvent) error {
	data, err := json.Marshal(evt)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", evt.Type, data)
	return err
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
