package discovery_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"mesh-bot/internal/discovery"
)

func TestLANBeaconAndDiscover(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Use a dedicated test UDP port so we don't collide with a running MeshBot.app
	const testPort = 19899
	if err := discovery.StartBeaconOnPort(ctx, testPort, ":19810", "TeamHub"); err != nil {
		t.Fatalf("StartBeaconOnPort failed: %v", err)
	}
	time.Sleep(100 * time.Millisecond)

	ann, err := discovery.DiscoverOnPort(ctx, testPort, 2*time.Second)
	if err != nil {
		t.Fatalf("DiscoverOnPort failed: %v", err)
	}
	if ann.HubName != "TeamHub" || !strings.HasSuffix(ann.HubURL, ":19810") {
		t.Fatalf("unexpected announcement: %+v", ann)
	}
}
