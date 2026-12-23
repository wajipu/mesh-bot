package agent

import (
	"encoding/json"
	"os"
	"path/filepath"

	"mesh-bot/internal/protocol"
)

type persistedHistory struct {
	Reviews   []protocol.ReviewReport   `json:"reviews"`
	Conflicts []protocol.ConflictReport `json:"conflicts"`
}

func (a *Agent) historyPath() string {
	if a.cfgPath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(a.cfgPath), "history.json")
}

func (a *Agent) loadHistory() {
	p := a.historyPath()
	if p == "" {
		return
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return
	}
	var h persistedHistory
	if err := json.Unmarshal(data, &h); err != nil {
		return
	}
	a.mu.Lock()
	if len(a.state.Reviews) == 0 && len(h.Reviews) > 0 {
		a.state.Reviews = h.Reviews
	}
	if len(a.state.Conflicts) == 0 && len(h.Conflicts) > 0 {
		a.state.Conflicts = h.Conflicts
	}
	a.mu.Unlock()
}

func (a *Agent) saveHistory() {
	p := a.historyPath()
	if p == "" {
		return
	}
	a.mu.RLock()
	h := persistedHistory{
		Reviews:   append([]protocol.ReviewReport(nil), a.state.Reviews...),
		Conflicts: append([]protocol.ConflictReport(nil), a.state.Conflicts...),
	}
	a.mu.RUnlock()

	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	if data, err := json.MarshalIndent(h, "", "  "); err == nil {
		_ = os.WriteFile(p, data, 0o644)
	}
}
