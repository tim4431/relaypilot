//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"tailscale.com/derp/derpserver"
	"tailscale.com/envknob"
	_ "tailscale.com/feature/relayserver" // Registers the real UDP relay extension for the test server.
	"tailscale.com/ipn"
	"tailscale.com/net/netns"
	"tailscale.com/net/stun/stuntest"
	"tailscale.com/tailcfg"
	"tailscale.com/tsnet"
	"tailscale.com/tstest/integration/testcontrol"
	"tailscale.com/types/key"
	"tailscale.com/types/logger"
)

// The controller normally re-execs its own binary. In integration tests the
// executable is the Go test runner, so dispatch worker subprocesses to main.
func init() {
	if os.Getenv("RELAYPILOT_INTEGRATION_WORKER") == "1" && len(os.Args) > 1 && os.Args[1] == "--worker" {
		netns.SetEnabled(false)
		main()
		os.Exit(0)
	}
}

type loopbackSTUN struct{}

func (loopbackSTUN) ListenPacket(ctx context.Context, network, _ string) (net.PacketConn, error) {
	var lc net.ListenConfig
	return lc.ListenPacket(ctx, network, "127.0.0.1:0")
}

// Local control plane, DERP and STUN. No credentials, account, TUN device or
// existing tailscaled instance are required.
func isolatedControl(t *testing.T) string {
	t.Helper()
	for _, name := range []string{
		"TS_AUTHKEY", "TS_AUTH_KEY", "TS_CLIENT_ID", "TS_CLIENT_SECRET", "TS_ID_TOKEN",
		"RELAYPILOT_AUTO_KEY_FILE", "RELAYPILOT_RELAY_KEY_FILE",
		"TS_AUDIENCE", "RELAYPILOT_AUTHKEY_FILE", "TS_DEBUG_ALWAYS_USE_DERP", "TS_DEBUG_NEVER_DIRECT_UDP",
	} {
		envknob.SetenvForTest(t, name, "")
	}
	for _, name := range []string{
		"IN_TS_TEST", "TS_NO_LOGS_NO_SUPPORT", "TS_PANIC_IF_HIT_MAIN_CONTROL", "TS_DISABLE_PORTMAPPER",
		"TS_ASSUME_NETWORK_UP_FOR_TEST", "TS_DEBUG_OMIT_LOCAL_ADDRS", "RELAYPILOT_INTEGRATION_WORKER",
	} {
		envknob.SetenvForTest(t, name, "1")
	}
	netns.SetEnabled(false)
	t.Cleanup(func() { netns.SetEnabled(true) })
	stun, cleanup := stuntest.ServeWithPacketListener(t, loopbackSTUN{})
	t.Cleanup(cleanup)
	derp := derpserver.New(key.NewNode(), logger.Discard)
	t.Cleanup(func() { derp.Close() })
	https := httptest.NewTLSServer(derpserver.Handler(derp))
	t.Cleanup(https.Close)
	node := &tailcfg.DERPNode{
		Name: "1a", RegionID: 1, HostName: "127.0.0.1", IPv4: "127.0.0.1", IPv6: "none",
		STUNPort: stun.Port, STUNTestIP: "127.0.0.1",
		DERPPort: https.Listener.Addr().(*net.TCPAddr).Port, InsecureForTests: true,
	}
	control := &testcontrol.Server{
		DERPMap: &tailcfg.DERPMap{Regions: map[tailcfg.DERPRegionID]*tailcfg.DERPRegion{
			1: {RegionID: 1, RegionCode: "local", Nodes: []*tailcfg.DERPNode{node}},
		}},
		PeerRelayGrants: true,
		AllOnline:       true,
		Logf:            logger.Discard,
	}
	control.HTTPTestServer = httptest.NewUnstartedServer(control)
	control.HTTPTestServer.Start()
	t.Cleanup(control.HTTPTestServer.Close)
	url := control.HTTPTestServer.URL
	t.Setenv("TS_NETCHECK_GENERATE_204_URL", url+"/generate_204")
	t.Setenv("TS_CONTROL_URL", url)
	t.Setenv("RELAYPILOT_CONTROL_URL", url)
	return url
}

func TestRelayIntegration(t *testing.T) {
	url := isolatedControl(t)
	ctx, cancel := context.WithTimeout(t.Context(), 110*time.Second)
	t.Cleanup(cancel)
	node := func(name string) (*tsnet.Server, string) {
		t.Helper()
		s := &tsnet.Server{Dir: t.TempDir(), Hostname: name, ControlURL: url, UserLogf: logger.Discard}
		t.Cleanup(func() { s.Close() })
		st, err := s.Up(ctx)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return s, st.TailscaleIPs[0].String()
	}
	relay, _ := node("test-relay")
	lc, err := relay.LocalClient()
	if err != nil {
		t.Fatal(err)
	}
	enableRelay := func(enabled bool) {
		t.Helper()
		mp := &ipn.MaskedPrefs{RelayServerPortSet: true}
		if enabled {
			mp.RelayServerPort = new(uint16)
		}
		if _, err := lc.EditPrefs(ctx, mp); err != nil {
			t.Fatal(err)
		}
	}
	enableRelay(true)
	target, targetIP := node("echo-target")
	listener, err := target.Listen("tcp", ":22000")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	targetClient, err := target.LocalClient()
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				io.Copy(conn, conn)
			}()
		}
	}()

	worker := func(name string, noDirect bool) *workerClient {
		t.Helper()
		w, err := startWorker(ctx, t.TempDir(), name, noDirect)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { w.Close() })
		return w
	}
	normal := worker("test-normal", false)
	special := worker("test-no-direct", true)

	r := makeRoute(ctx, Rule{
		ID: "echo", Target: targetIP, Port: 22000, Mode: "prefer-relay", Enabled: true,
	}, map[string]channel{"auto": normal, "relay": special})
	t.Cleanup(r.stop)
	waitPath := func(want, specialPath string) {
		t.Helper()
		// magicsock spaces relay discovery attempts at least 30s apart.
		deadline := time.Now().Add(48 * time.Second)
		for ctx.Err() == nil && time.Now().Before(deadline) {
			r.probe(false)
			v := r.snapshot()
			if v.Active == want && v.Auto.Path == "direct" && v.Relay.Path == specialPath {
				t.Logf("normal=%s special=%s selected=%s", v.Auto.Path, v.Relay.Path, v.Active)
				return
			}
			time.Sleep(150 * time.Millisecond)
		}
		v := r.snapshot()
		t.Fatalf("expected selected=%s with normal=direct special=%s, got %s with %s and %s", want, specialPath, v.Active, v.Auto.Path, v.Relay.Path)
	}
	local, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { local.Close() })
	payload := bytes.Repeat([]byte("relaypilot-loopback\x00"), 4096)
	echo := func(want string) net.Conn {
		t.Helper()
		c, err := net.DialTimeout("tcp4", local.Addr().String(), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		down, err := local.Accept()
		if err != nil {
			t.Fatal(err)
		}
		go r.serve(down)
		c.SetDeadline(time.Now().Add(12 * time.Second))
		roundTrip := func(data []byte) {
			t.Helper()
			if _, err := c.Write(data); err != nil {
				t.Fatalf("%s TCP write: %v", want, err)
			}
			got := make([]byte, len(data))
			if _, err := io.ReadFull(c, got); err != nil || !bytes.Equal(data, got) {
				t.Fatalf("%s TCP echo mismatch (err %v)", want, err)
			}
			if v := r.snapshot(); v.Active != want {
				t.Fatalf("unexpected TCP fallback to %s", v.Active)
			}
		}

		via, err := r.workers[want].Status(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// A successful outbound discovery probe can precede the reverse
		// path switching away from DERP. Let both ends converge on this
		// stream before taking the baseline for the measured payload.
		type sample struct {
			rx       int64
			vni      string
			tx1, tx2 uint64
		}
		measure := func() (sample, bool) {
			t.Helper()
			st, err := targetClient.Status(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range st.Peer {
				if len(p.TailscaleIPs) == 0 || p.TailscaleIPs[0].String() != via.IP {
					continue
				}
				m := sample{rx: p.RxBytes}
				if want == "auto" {
					return m, p.CurAddr != ""
				}
				_, m.vni, _ = strings.Cut(p.PeerRelay, ":vni:")
				if m.vni == "" {
					return m, false
				}
				// Multiple pairs can be negotiating at once. Count only the
				// relay session the target reports for the selected worker.
				status, err := lc.DebugPeerRelaySessions(ctx)
				if err != nil {
					t.Fatal(err)
				}
				for _, s := range status.Sessions {
					if strconv.FormatUint(uint64(s.VNI), 10) == m.vni {
						m.tx1, m.tx2 = s.Client1.BytesTx, s.Client2.BytesTx
						return m, true
					}
				}
				return m, false
			}
			return sample{}, false
		}

		var before, after sample
		deadline := time.Now().Add(5 * time.Second)
		for {
			roundTrip([]byte("warmup"))
			var ready bool
			before, ready = measure()
			if ready {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("target did not confirm path via %s: %+v", want, before)
			}
			time.Sleep(100 * time.Millisecond)
		}
		roundTrip(payload)
		after, ready := measure()
		if !ready || after.rx-before.rx < int64(len(payload)) {
			t.Fatalf("target did not confirm full payload via %s: before=%+v after=%+v", want, before, after)
		}
		if want == "relay" {
			if after.vni != before.vni || after.tx1 < before.tx1+uint64(len(payload)) || after.tx2 < before.tx2+uint64(len(payload)) {
				t.Fatalf("relay did not carry %d bytes both ways: before=%+v after=%+v", len(payload), before, after)
			}
			t.Logf("peer relay forwarded %d+%d bytes for %d-byte echo", after.tx1-before.tx1, after.tx2-before.tx2, len(payload))
		}
		c.SetDeadline(time.Time{})
		return c
	}

	// Both paths work. The preferred channel must carry the application
	// payload, not just the discovery probes.
	waitPath("relay", "peer-relay")
	old := echo("relay")
	checkSpeedChannels(t, ctx, target, r, old)
	assertRetired := func(c net.Conn) {
		t.Helper()
		c.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := c.Read(make([]byte, 1)); err != io.EOF {
			t.Fatalf("old stream should be closed, got %v", err)
		}
	}

	// Disable only the test relay. The dedicated worker can still use
	// DERP. The controller should instead pick direct and retire the stream.
	enableRelay(false)
	waitPath("auto", "derp")
	assertRetired(old)
	direct := echo("auto")

	// The dedicated worker must rediscover the relay without intervention.
	enableRelay(true)
	waitPath("relay", "peer-relay")
	assertRetired(direct)
	echo("relay").Close()
}

// Exercise both workers while an application stream is active. Measuring the
// alternate channel must leave both the chosen route and the stream intact.
func checkSpeedChannels(t *testing.T, ctx context.Context, target *tsnet.Server, r *route, stream net.Conn) {
	t.Helper()
	ln, err := target.Listen("tcp", ":18788")
	if err != nil {
		t.Fatal(err)
	}
	serverCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- serveSpeed(serverCtx, ln) }()
	defer func() {
		stop()
		if err := <-done; err != nil && err != context.Canceled {
			t.Errorf("speed receiver: %v", err)
		}
	}()

	c := newController(ctx, t.TempDir(), "127.0.0.1", false, time.Minute, r.workers)
	initial := r.snapshot()
	c.entries[initial.ID] = entry{route: r}
	handler := c.handler("")
	for _, test := range []struct{ channel, path string }{{"relay", "peer-relay"}, {"auto", "direct"}} {
		url := "http://127.0.0.1:18787/api/routes/" + initial.ID + "/speed/" + test.channel
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, url, nil)
		req.Header.Set("X-CSRF-Token", c.csrf)
		reply := httptest.NewRecorder()
		handler.ServeHTTP(reply, req)
		if reply.Code != http.StatusOK {
			t.Fatalf("%s speed test HTTP %d: %s", test.channel, reply.Code, reply.Body)
		}
		var got struct {
			UploadMbps, DownloadMbps   float64
			UploadBytes, DownloadBytes uint64
			Before, After              string
		}
		if err := json.Unmarshal(reply.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.Before != test.path || got.After != test.path || got.UploadMbps <= 0 || got.DownloadMbps <= 0 ||
			got.UploadBytes == 0 || got.DownloadBytes == 0 || got.UploadBytes > 16<<20 || got.DownloadBytes > 16<<20 {
			t.Fatalf("unexpected %s speed test: %+v", test.channel, got)
		}
		if v := r.snapshot(); v.Active != initial.Active || v.Rule != initial.Rule || v.Connections != 1 {
			t.Fatalf("%s speed test changed application route: %+v", test.channel, v)
		}
		t.Logf("%s speed test: %.2f Mbps up, %.2f Mbps down", test.path, got.UploadMbps, got.DownloadMbps)
	}
	stream.SetDeadline(time.Now().Add(12 * time.Second))
	defer stream.SetDeadline(time.Time{})
	msg := []byte("still connected")
	if _, err := stream.Write(msg); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(stream, buf); err != nil || !bytes.Equal(buf, msg) {
		t.Fatalf("application stream interrupted by speed test (err %v)", err)
	}
}
