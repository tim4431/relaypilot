package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type speedWorker struct {
	demoChannel
	dial   func(context.Context, string) (net.Conn, error)
	probes int
}

func (s *speedWorker) Dial(ctx context.Context, addr string) (net.Conn, error) {
	return s.dial(ctx, addr)
}
func (s *speedWorker) Probe(context.Context, string) (Probe, error) {
	s.probes++
	if s.probes == 1 {
		return Probe{Path: "peer-relay"}, nil
	}
	return Probe{Path: "derp"}, nil
}

func speedFixture(t *testing.T, w *speedWorker) *controller {
	t.Helper()
	c := newController(t.Context(), t.TempDir(), "127.0.0.1", false, time.Minute, map[string]channel{"relay": w})
	r := makeRoute(t.Context(), Rule{Target: "100.80.0.1", Port: 22000, Mode: "prefer-relay", Enabled: true}, c.workers)
	c.entries["example"] = entry{route: r}
	t.Cleanup(c.close)
	return c
}

func speedRequest(c *controller, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "http://127.0.0.1:18787/api/routes/"+path, nil)
	req.Header.Set("X-CSRF-Token", c.csrf)
	reply := httptest.NewRecorder()
	c.handler("").ServeHTTP(reply, req)
	return reply
}

func TestSpeedMeasurement(t *testing.T) {
	worker := &speedWorker{dial: func(ctx context.Context, addr string) (net.Conn, error) {
		if addr != "100.80.0.1:18788" {
			t.Fatalf("unexpected target: %s", addr)
		}
		a, b := net.Pipe()
		go func() { defer b.Close(); speedReceiver(b) }()
		return a, nil
	}}
	c := speedFixture(t, worker)
	reply := speedRequest(c, "example/speed/relay")
	var got speedResult
	if reply.Code != 200 || json.Unmarshal(reply.Body.Bytes(), &got) != nil {
		t.Fatalf("response: %d %s", reply.Code, reply.Body)
	}
	if got.Before != "peer-relay" || got.After != "derp" || got.UploadBytes != speedBytes || got.DownloadBytes != speedBytes || got.UploadMbps <= 0 || got.DownloadMbps <= 0 {
		t.Fatalf("unexpected measurement %+v", got)
	}
}

func TestSpeedRejectsUnknownProtocol(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	done := make(chan error, 1)
	go func() {
		_, err := measureSpeed(t.Context(), &speedWorker{dial: func(context.Context, string) (net.Conn, error) { return a, nil }}, "100.80.0.1")
		done <- err
	}()
	if !expectSpeed(b, speedHello) {
		t.Fatal("missing greeting")
	}
	if _, err := io.WriteString(b, strings.Repeat("x", len(speedReady))); err != nil {
		t.Fatal(err)
	}
	if n, err := b.Read(make([]byte, 1)); n != 0 || err != io.EOF {
		t.Fatalf("bulk data before valid handshake (n=%d, err=%v)", n, err)
	}
	if err := <-done; err == nil {
		t.Fatal("unexpected protocol accepted")
	}
}

func TestSpeedRouteCancellation(t *testing.T) {
	accepted := make(chan struct{})
	worker := &speedWorker{dial: func(ctx context.Context, addr string) (net.Conn, error) {
		a, b := net.Pipe()
		go func() {
			defer b.Close()
			if expectSpeed(b, speedHello) {
				close(accepted)
			}
			io.Copy(io.Discard, b)
		}()
		return a, nil
	}}
	c := speedFixture(t, worker)
	done := make(chan int, 1)
	go func() { done <- speedRequest(c, "example/speed/relay").Code }()
	select {
	case <-accepted:
	case <-time.After(time.Second):
		t.Fatal("expected handshake")
	}
	if code := speedRequest(c, "example/speed/relay").Code; code != 409 {
		t.Fatalf("simultaneous test: %d", code)
	}
	c.entries["example"].stop()
	select {
	case code := <-done:
		if code != 409 {
			t.Fatalf("route cancellation: %d", code)
		}
	case <-time.After(time.Second):
		t.Fatal("route cancellation did not close connection")
	}
}

func TestSpeedValidation(t *testing.T) {
	for _, host := range []string{"0.0.0.0", "127.0.0.1", "100.100.100.100", "100.128.0.1", "::1"} {
		if runSpeedServer(host) == nil {
			t.Fatalf("invalid receiver: %s", host)
		}
	}
	c := speedFixture(t, &speedWorker{})
	check := func(path string, want int) {
		t.Helper()
		if code := speedRequest(c, path).Code; code != want {
			t.Fatalf("%s got %d, want %d", path, code, want)
		}
	}
	check("example/speed/bad", 400)
	check("missing/speed/relay", 404)
	c.demo = true
	check("example/speed/relay", 400)
	c.demo = false
	c.entries["example"].view.Enabled = false
	check("example/speed/relay", 400)
}

// One 32 KiB block every 100 ms is approximately 2.62 Mbps. On a slow
// link the measurement must end at the time limit, not at 16 MiB.
type pacedSpeedConn struct{ net.Conn }

func (c pacedSpeedConn) Write(b []byte) (int, error) {
	if len(b) > 1024 {
		time.Sleep(100 * time.Millisecond)
	}
	return c.Conn.Write(b)
}
func TestSpeedTimeLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		worker := &speedWorker{dial: func(context.Context, string) (net.Conn, error) {
			a, b := net.Pipe()
			go func() { defer b.Close(); speedReceiver(pacedSpeedConn{b}) }()
			return pacedSpeedConn{a}, nil
		}}
		start := time.Now()
		got, err := measureSpeed(t.Context(), worker, "100.80.0.1")
		if err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(start); elapsed < 2*speedWindow || elapsed > 2*speedWindow+time.Second {
			t.Fatalf("unexpected duration %v", elapsed)
		}
		for _, rate := range []float64{got.UploadMbps, got.DownloadMbps} {
			if rate < 2.5 || rate > 2.7 {
				t.Fatalf("wrong Mbps: %+v", got)
			}
		}
	})
}
