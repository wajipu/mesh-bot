package agent_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"mesh-bot/internal/agent"
	"mesh-bot/internal/config"
	"mesh-bot/internal/hub"
	"mesh-bot/internal/protocol"
)

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
}

func setupOriginAndClones(t *testing.T) (aliceRepo, bobRepo string) {
	t.Helper()
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	seed := filepath.Join(root, "seed")
	aliceRepo = filepath.Join(root, "alice-repo")
	bobRepo = filepath.Join(root, "bob-repo")

	runGit(t, root, "init", "--bare", "-b", "main", origin)
	runGit(t, root, "clone", origin, seed)
	runGit(t, seed, "checkout", "-b", "main")

	mustWrite(t, filepath.Join(seed, "service.go"), `package demo

func Greet() string {
	return "hello"
}
`)
	mustWrite(t, filepath.Join(seed, "pricing.go"), `package demo

func CalculatePrice(amount int) int {
	return amount * 2
}
`)
	runGit(t, seed, "add", ".")
	runGit(t, seed, "commit", "-m", "initial commit")
	runGit(t, seed, "push", "-u", "origin", "main")

	runGit(t, root, "clone", origin, aliceRepo)
	runGit(t, root, "clone", origin, bobRepo)
	return aliceRepo, bobRepo
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", desc)
}

func TestMultiPeerTextAndSemanticConflicts(t *testing.T) {
	aliceRepo, bobRepo := setupOriginAndClones(t)

	// Start real Hub on ephemeral port
	h := hub.New()
	boundAddr, err := h.Start("127.0.0.1:0")
	if err != nil {
		t.Fatalf("start hub: %v", err)
	}
	defer h.Shutdown(context.Background())
	hubURL := "http://" + boundAddr

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Start Alice's Agent (mock AI for deterministic CI testing)
	aliceCfg := &config.Config{
		PeerID:            "peer-alice",
		DisplayName:       "Alice",
		HubURL:            hubURL,
		AICLI:             "mock",
		AITimeoutSec:      15,
		AutoSelfReview:    true,
		AutoGuardCheck:    true,
		AutoSemanticCheck: true,
		EnableWIPWatch:    false,
		PollIntervalSec:   30,
	}
	alice := agent.New(aliceCfg, "")
	if err := alice.Start(ctx); err != nil {
		t.Fatalf("start alice: %v", err)
	}
	defer alice.Stop()
	if _, err := alice.AddRepo(ctx, aliceRepo, false); err != nil {
		t.Fatalf("alice add repo: %v", err)
	}

	// Start Bob's Agent
	bobCfg := &config.Config{
		PeerID:            "peer-bob",
		DisplayName:       "Bob",
		HubURL:            hubURL,
		AICLI:             "mock",
		AITimeoutSec:      15,
		AutoSelfReview:    true,
		AutoGuardCheck:    true,
		AutoSemanticCheck: true,
		EnableWIPWatch:    false,
		PollIntervalSec:   30,
	}
	bob := agent.New(bobCfg, "")
	if err := bob.Start(ctx); err != nil {
		t.Fatalf("start bob: %v", err)
	}
	defer bob.Stop()
	if _, err := bob.AddRepo(ctx, bobRepo, false); err != nil {
		t.Fatalf("bob add repo: %v", err)
	}

	// Wait until both peers are online on Hub
	waitForCondition(t, 5*time.Second, "both Alice and Bob online", func() bool {
		st := h.StateSnapshot()
		online := 0
		for _, p := range st.Peers {
			if p.Online {
				online++
			}
		}
		return online >= 2
	})

	// --- Scenario 1: L1 Textual conflict (Alice unpushed commit vs Bob uncommitted WIP) ---
	bobWIPContent := `package demo

func Greet() string {
	return "hello from Bob WIP"
}
`
	mustWrite(t, filepath.Join(bobRepo, "service.go"), bobWIPContent)

	runGit(t, aliceRepo, "checkout", "-b", "feat/alice-greet")
	mustWrite(t, filepath.Join(aliceRepo, "service.go"), `package demo

// TODO: polish greeting
func Greet() string {
	return "hello from Alice"
}
`)
	runGit(t, aliceRepo, "add", "service.go")
	runGit(t, aliceRepo, "commit", "-m", "alice updates greeting")

	alice.TriggerAllReviews(ctx)

	// Verify Alice's own Bot completed Self-Review (finds TODO -> ReviewWarn)
	waitForCondition(t, 8*time.Second, "Alice self-review report", func() bool {
		for _, r := range h.StateSnapshot().Reviews {
			if r.PeerID == "peer-alice" && r.Status == protocol.ReviewWarn {
				return true
			}
		}
		return false
	})

	// Verify Bob's Guard Bot detected L1 textual conflict in service.go
	waitForCondition(t, 8*time.Second, "Bob guard bot detects L1 text conflict", func() bool {
		for _, c := range h.StateSnapshot().Conflicts {
			if c.SourcePeerID == "peer-alice" && c.TargetPeerID == "peer-bob" &&
				c.CheckerPeerID == "peer-bob" &&
				(c.Status == protocol.ConflictText || c.Status == protocol.ConflictBoth) &&
				len(c.TextConflicts) > 0 && c.TextConflicts[0].File == "service.go" {
				return true
			}
		}
		return false
	})

	// Verify Bob's working tree was NOT polluted at all!
	gotBobContent, err := os.ReadFile(filepath.Join(bobRepo, "service.go"))
	if err != nil {
		t.Fatalf("read bob service.go: %v", err)
	}
	if string(gotBobContent) != bobWIPContent {
		t.Fatalf("Bob working tree was modified! got:\n%s", string(gotBobContent))
	}

	// --- Scenario 2: L2 Semantic / Interface conflict across DIFFERENT files ---
	// Reset Bob's service.go so there's no textual conflict, and add a new caller in handler.go
	runGit(t, bobRepo, "checkout", "--", "service.go")
	mustWrite(t, filepath.Join(bobRepo, "handler.go"), `package demo

func HandleOrder() int {
	return CalculatePrice(100)
}
`)
	runGit(t, bobRepo, "add", "handler.go")
	runGit(t, bobRepo, "commit", "-m", "bob calls CalculatePrice")

	// Alice switches back to main -> new branch and renames CalculatePrice in pricing.go
	runGit(t, aliceRepo, "checkout", "main")
	runGit(t, aliceRepo, "checkout", "-b", "feat/alice-rename-price")
	mustWrite(t, filepath.Join(aliceRepo, "pricing.go"), `package demo

func CalculateDiscountedPrice(amount int, rate float64) int {
	return int(float64(amount) * rate)
}
`)
	runGit(t, aliceRepo, "add", "pricing.go")
	runGit(t, aliceRepo, "commit", "-m", "alice renames CalculatePrice")

	alice.TriggerAllReviews(ctx)

	// Verify Bob's Guard Bot detects L2 Semantic Conflict even with zero text conflicts!
	waitForCondition(t, 8*time.Second, "Bob guard bot detects L2 semantic conflict", func() bool {
		for _, c := range h.StateSnapshot().Conflicts {
			if c.SourcePeerID == "peer-alice" && c.TargetPeerID == "peer-bob" &&
				c.SourceBranch == "feat/alice-rename-price" &&
				c.Status == protocol.ConflictSemantic &&
				len(c.SemanticConflicts) > 0 {
				return true
			}
		}
		return false
	})
}
