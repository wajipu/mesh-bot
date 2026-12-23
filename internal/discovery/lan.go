package discovery

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"strings"
	"time"
)

const (
	// DefaultPort is the UDP port used for zero-config LAN Hub auto-discovery.
	DefaultPort  = 19819
	probeMessage = "MESHBOT_DISCOVER_V1"
)

// Announcement is broadcast by an active MeshBot Hub on the LAN.
type Announcement struct {
	Type     string `json:"type"`
	HubURL   string `json:"hub_url"`
	HubName  string `json:"hub_name"`
	Hostname string `json:"hostname"`
}

// StartBeacon runs a lightweight UDP responder & periodic LAN broadcaster for the Hub.
// Stops cleanly when ctx is canceled.
func StartBeacon(ctx context.Context, hubListenAddr, hubName string) error {
	return StartBeaconOnPort(ctx, DefaultPort, hubListenAddr, hubName)
}

// StartBeaconOnPort allows specifying a custom UDP port (useful in tests).
func StartBeaconOnPort(ctx context.Context, udpPort int, hubListenAddr, hubName string) error {
	addr := &net.UDPAddr{IP: net.IPv4zero, Port: udpPort}
	conn, err := net.ListenUDP("udp4", addr)
	if err != nil {
		return err
	}

	hostname, _ := os.Hostname()
	if hubName == "" {
		hubName = hostname
	}
	ann := Announcement{
		Type:     "meshbot_hub",
		HubURL:   "http://" + resolveLANAddr(hubListenAddr),
		HubName:  hubName,
		Hostname: hostname,
	}
	payload, _ := json.Marshal(ann)

	go func() {
		<-ctx.Done()
		_ = conn.Close()
	}()

	// Responder loop: reply immediately to any peer sending MESHBOT_DISCOVER_V1
	go func() {
		buf := make([]byte, 512)
		for {
			n, remote, err := conn.ReadFromUDP(buf)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				continue
			}
			msg := strings.TrimSpace(string(buf[:n]))
			if msg == probeMessage {
				_, _ = conn.WriteToUDP(payload, remote)
			}
		}
	}()

	// Periodic broadcast loop: announce Hub presence every 4 seconds
	go func() {
		tk := time.NewTicker(4 * time.Second)
		defer tk.Stop()
		sendBroadcasts(conn, udpPort, payload)
		for {
			select {
			case <-ctx.Done():
				return
			case <-tk.C:
				sendBroadcasts(conn, udpPort, payload)
			}
		}
	}()

	log.Printf("[discovery] LAN UDP beacon active on :%d announcing %s", udpPort, ann.HubURL)
	return nil
}

// Discover probes the local network for an active MeshBot Hub and returns the first valid Announcement.
func Discover(ctx context.Context, timeout time.Duration) (*Announcement, error) {
	return DiscoverOnPort(ctx, DefaultPort, timeout)
}

// DiscoverOnPort probes a specific UDP port (useful in tests).
func DiscoverOnPort(ctx context.Context, udpPort int, timeout time.Duration) (*Announcement, error) {
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	_ = conn.SetDeadline(time.Now().Add(timeout))
	probe := []byte(probeMessage)

	// Send probe to global broadcast, subnet broadcasts, and loopback (for single-machine testing)
	sendBroadcasts(conn, udpPort, probe)
	_, _ = conn.WriteToUDP(probe, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: udpPort})

	buf := make([]byte, 1024)
	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		n, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			return nil, fmt.Errorf("未在局域网发现 MeshBot Hub（超时 %s）", timeout)
		}
		var ann Announcement
		if err := json.Unmarshal(buf[:n], &ann); err == nil && ann.Type == "meshbot_hub" && ann.HubURL != "" {
			return &ann, nil
		}
	}
}

func sendBroadcasts(conn *net.UDPConn, udpPort int, payload []byte) {
	targets := []net.IP{net.IPv4bcast}
	ifaces, err := net.Interfaces()
	if err == nil {
		for _, iface := range ifaces {
			if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagBroadcast == 0 || iface.Flags&net.FlagLoopback != 0 {
				continue
			}
			addrs, _ := iface.Addrs()
			for _, a := range addrs {
				ipnet, ok := a.(*net.IPNet)
				if !ok || ipnet.IP.To4() == nil || len(ipnet.Mask) != 4 {
					continue
				}
				ip4 := ipnet.IP.To4()
				bcast := make(net.IP, 4)
				for i := 0; i < 4; i++ {
					bcast[i] = ip4[i] | ^ipnet.Mask[i]
				}
				targets = append(targets, bcast)
			}
		}
	}
	for _, ip := range targets {
		_, _ = conn.WriteToUDP(payload, &net.UDPAddr{IP: ip, Port: udpPort})
	}
}

func resolveLANAddr(listenAddr string) string {
	_, port, err := net.SplitHostPort(listenAddr)
	if err != nil || port == "" {
		port = "19810"
	}
	ifaces, err := net.Interfaces()
	if err == nil {
		for _, iface := range ifaces {
			if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
				continue
			}
			addrs, _ := iface.Addrs()
			for _, addr := range addrs {
				if ipnet, ok := addr.(*net.IPNet); ok && ipnet.IP.To4() != nil {
					return net.JoinHostPort(ipnet.IP.String(), port)
				}
			}
		}
	}
	return "127.0.0.1:" + port
}
