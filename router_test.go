package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPriority(t *testing.T) {
	direct := Probe{Path: "direct", MS: 2}
	peer := Probe{Path: "peer-relay", MS: 60}
	derp := Probe{Path: "derp", MS: 50}
	offline := Probe{Path: "offline"}
	for _, test := range []struct {
		mode string
		a, b Probe
		want string
	}{
		{"prefer-relay", direct, peer, "relay"},
		{"prefer-relay", direct, derp, "auto"},
		{"prefer-relay", derp, peer, "relay"},
		{"prefer-relay", peer, derp, "auto"},
		{"prefer-relay", offline, derp, "relay"},
		{"prefer-relay", offline, offline, ""},
		{"no-direct", direct, offline, "relay"},
		{"auto", direct, peer, "auto"},
		{"latency", direct, peer, "auto"},
		{"latency", derp, direct, "relay"},
	} {
		if result := choose(test.mode, test.a, test.b); result != test.want {
			t.Errorf("%+v got %s", test, result)
		}
	}
}

func TestHysteresis(t *testing.T) {
	r := makeRoute(t.Context(), Rule{Enabled: true, Mode: "latency"}, nil)
	defer r.stop()
	a := Probe{Path: "direct", MS: 100}
	b := Probe{Path: "peer-relay", MS: 110}
	r.update(a, b, false)
	want := func(path string) {
		t.Helper()
		if r.snapshot().Active != path {
			t.Fatalf("expected %s, got %+v", path, r.snapshot())
		}
	}
	want("auto")
	b.MS = 91
	r.update(a, b, false)
	r.update(a, b, false)
	want("auto")
	b.MS = 70
	r.update(a, b, false)
	want("auto")
	r.update(a, b, false)
	want("relay")
	r.update(a, Probe{Path: "offline"}, true)
	want("auto")
}

func TestHTTPRules(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	workers := map[string]channel{"auto": demoChannel{false}, "relay": demoChannel{true}}
	c := newController(ctx, dir, "127.0.0.1", false, time.Minute, workers)
	defer c.close()
	handler := c.handler("local-test-admin")
	req := func(method, path string, rule any, host, token, pw string, expected int) []byte {
		t.Helper()
		b, _ := json.Marshal(rule)
		r := httptest.NewRequest(method, path, bytes.NewReader(b))
		r.Host = host
		r.SetBasicAuth("admin", pw)
		r.Header.Set("X-CSRF-Token", token)
		reply := httptest.NewRecorder()
		handler.ServeHTTP(reply, r)
		if reply.Code != expected {
			t.Fatalf("got %d, want %d (%s)", reply.Code, expected, reply.Body)
		}
		return reply.Body.Bytes()
	}
	const host, pw = "localhost:18787", "local-test-admin"
	const api = "/api/routes"
	if got := string(req("GET", "/healthz", nil, host, "", "", 200)); got != "ok\n" {
		t.Fatalf("unexpected health response %q", got)
	}
	req("HEAD", "/healthz", nil, host, "", "", 200)
	req("POST", "/healthz", nil, host, "", "", 401)
	req("GET", "/healthz", nil, "other.invalid:18787", "", "", 403)
	req("GET", "/", nil, host, "", "", 401)
	req("GET", "/api/state", nil, host, "", "", 401)
	req("GET", "/api/state", nil, "other.invalid:18787", "", pw, 403)
	req("POST", api, nil, host, "", pw, 403)
	r := Rule{Name: "sample", Listen: 23125, Port: 22000, Target: "100.80.0.1", Mode: "prefer-relay"}
	b := req("POST", api, r, host, c.csrf, pw, 200)
	var result struct{ ID string }
	if json.Unmarshal(b, &result) != nil || result.ID == "" {
		t.Fatal("missing id")
	}
	req("POST", api, r, host, c.csrf, pw, 400)
	r.ID = result.ID
	for _, bad := range []string{"8.8.8.8", "100.100.100.100", "100.128.0.1", "127.0.0.1", "::1", "not-an-ip"} {
		invalid := r
		invalid.Target = bad
		req("POST", api, invalid, host, c.csrf, pw, 400)
	}
	r.Mode = "latency"
	req("POST", api, r, host, c.csrf, pw, 200)
	restart := newController(ctx, dir, "127.0.0.1", false, time.Minute, workers)
	defer restart.close()
	if err := restart.load(); err != nil {
		t.Fatal(err)
	}
	if got := restart.state(ctx).Routes; len(got) != 1 || got[0].Rule != r {
		t.Fatalf("bad restored routes %+v", got)
	}
	req("DELETE", api+"/"+r.ID, nil, host, c.csrf, pw, 200)
	if s := string(req("GET", "/api/state", nil, host, "", pw, 200)); !strings.Contains(s, `"routes":[]`) {
		t.Fatal("expected no routes")
	}
}

func TestDemoDefault(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  bool
		bad   bool
	}{
		{"", false, false},
		{"false", false, false},
		{"true", true, false},
		{" 1 ", true, false},
		{"0", false, false},
		{"invalid", false, true},
	} {
		t.Setenv("RELAYPILOT_DEMO", tc.value)
		if got, err := demoDefault(); got != tc.want || (err != nil) != tc.bad {
			t.Errorf("RELAYPILOT_DEMO=%q: got %v, %v", tc.value, got, err)
		}
	}
}

func TestDemoDoesNotListen(t *testing.T) {
	c := newController(t.Context(), "", "127.0.0.1", true, time.Minute, map[string]channel{"auto": demoChannel{}, "relay": demoChannel{true}})
	defer c.close()
	if err := c.load(); err != nil {
		t.Fatal(err)
	}
	for _, e := range c.entries {
		if e.listener != nil {
			t.Fatal("demo opened a TCP forwarding port")
		}
	}
	if n := len(c.state(t.Context()).Routes); n != 3 {
		t.Fatalf("%d demo rules", n)
	}
}

var _ http.Handler = (*workerAPI)(nil)
