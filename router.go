package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Rule struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Target  string `json:"target"`
	Port    int    `json:"port"`
	Listen  int    `json:"listen"`
	Mode    string `json:"mode"`
	Enabled bool   `json:"enabled"`
}

func (r Rule) validate() error {
	if strings.TrimSpace(r.Name) == "" || len([]rune(r.Name)) > 80 {
		return errors.New("名称需为 1 到 80 个字符")
	}
	ip, err := netip.ParseAddr(r.Target)
	if err != nil || !workerTarget(ip) {
		return errors.New("请输入实际对端的 Tailscale IPv4 地址")
	}
	if r.Listen < 1024 || r.Listen > 65535 || r.Listen == 18787 || r.Port < 1 || r.Port > 65535 {
		return errors.New("端口超出范围或为面板保留端口")
	}
	switch r.Mode {
	case "prefer-relay", "latency", "auto", "no-direct":
	default:
		return errors.New("无效的选路策略")
	}
	return nil
}

type View struct {
	Rule
	Auto        Probe  `json:"auto"`
	Relay       Probe  `json:"relay"`
	Active      string `json:"active"`
	Reason      string `json:"reason"`
	Checked     string `json:"checked"`
	Connections int    `json:"connections"`
	TX          uint64 `json:"tx"`
	RX          uint64 `json:"rx"`
}

func rank(p Probe) int {
	switch p.Path {
	case "peer-relay":
		return 3
	case "direct":
		return 2
	case "derp":
		return 1
	}
	return 0
}

// A route picks a worker, not a fixed UDP endpoint. Never label a DERP
// observation from the no-direct worker as a successful peer relay.
func choose(mode string, auto, relay Probe) string {
	switch mode {
	case "auto":
		return "auto"
	case "no-direct":
		return "relay"
	case "latency":
		if rank(auto) > 0 && rank(relay) > 0 {
			if relay.MS < auto.MS {
				return "relay"
			}
			return "auto"
		}
	}
	if rank(relay) > 0 && rank(relay) >= rank(auto) {
		return "relay"
	}
	if rank(auto) > 0 {
		return "auto"
	}
	return ""
}
func explain(p Probe) string {
	switch p.Path {
	case "peer-relay":
		return "已探测到 Peer Relay"
	case "direct":
		return "已探测到直连"
	case "derp":
		return "当前通过 DERP 中继"
	default:
		return "等待可用路径"
	}
}

type route struct {
	ctx       context.Context
	cancel    context.CancelFunc
	mu        sync.Mutex
	sample    sync.Mutex
	view      View
	workers   map[string]channel
	sessions  map[net.Conn]string
	tx, rx    atomic.Uint64
	candidate string
	votes     int
	hold      time.Time
}

func makeRoute(ctx context.Context, r Rule, workers map[string]channel) *route {
	ctx, cancel := context.WithCancel(ctx)
	unknown := Probe{Path: "unknown"}
	reason := "正在探测"
	if !r.Enabled {
		reason = "已停用"
	}
	return &route{ctx: ctx, cancel: cancel, workers: workers, sessions: make(map[net.Conn]string),
		view: View{Rule: r, Auto: unknown, Relay: unknown, Reason: reason}}
}
func (r *route) snapshot() View {
	r.mu.Lock()
	defer r.mu.Unlock()
	v := r.view
	v.TX = r.tx.Load()
	v.RX = r.rx.Load()
	v.Connections = len(r.sessions)
	return v
}
func (r *route) stop() {
	r.cancel()
	r.mu.Lock()
	defer r.mu.Unlock()
	for c := range r.sessions {
		c.Close()
	}
}
func (r *route) run(interval time.Duration) {
	for {
		r.probe(false)
		d := interval
		if v := r.snapshot(); v.Checked != "" && (v.Active == "" || v.Relay.Path == "derp") {
			d = min(interval, 10*time.Second)
		}
		select {
		case <-r.ctx.Done():
			return
		case <-time.After(d):
		}
	}
}

func (r *route) probe(manual bool) {
	r.sample.Lock()
	defer r.sample.Unlock()
	if r.ctx.Err() != nil {
		return
	}
	v := r.snapshot()
	if !v.Enabled {
		return
	}
	ctx, cancel := context.WithTimeout(r.ctx, 6*time.Second)
	defer cancel()
	get := func(name string) Probe {
		p, err := r.workers[name].Probe(ctx, v.Target)
		if err != nil {
			return Probe{Path: "offline"}
		}
		// Discovery can start on DERP. Let the transport converge before voting.
		if p.Path == "derp" && (manual || v.Checked == "" || v.Active == "relay" && v.Relay.Path == "peer-relay") {
			select {
			case <-ctx.Done():
				return p
			case <-time.After(650 * time.Millisecond):
			}
			if q, err := r.workers[name].Probe(ctx, v.Target); err == nil && rank(q) > 0 {
				return q
			}
		}
		return p
	}
	ch := make(chan Probe, 1)
	go func() { ch <- get("auto") }()
	relay := get("relay")
	auto := <-ch
	if r.ctx.Err() == nil {
		r.update(auto, relay, manual)
	}
}

func (r *route) update(auto, relay Probe, manual bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	v := &r.view
	v.Auto = auto
	v.Relay = relay
	v.Checked = time.Now().UTC().Format(time.RFC3339)
	next := choose(v.Mode, auto, relay)
	paths := map[string]Probe{"auto": auto, "relay": relay}
	old := v.Active
	if next == "" {
		v.Reason = "探测未收到回应，连接时重试"
		r.votes = 0
		if len(r.sessions) == 0 {
			v.Active = ""
		}
		return
	}
	if next != old && old != "" && !manual {
		if time.Now().Before(r.hold) && rank(paths[old]) > 0 {
			v.Reason = "TCP 回退冷却中"
			return
		}
		if v.Mode == "latency" && rank(paths[old]) > 0 && paths[next].MS >= paths[old].MS*0.85 {
			next = old
		}
		if next != old {
			if r.candidate != next {
				r.candidate = next
				r.votes = 0
			}
			r.votes++
			if r.votes < 2 {
				v.Reason = "候选路径变化，等待复测"
				return
			}
		}
	}
	r.votes = 0
	v.Reason = explain(paths[next])
	r.switchLocked(next)
}

// TCP streams cannot migrate across node identities. Close them so the
// application can authenticate a fresh stream; never replay accepted bytes.
func (r *route) switchLocked(next string) {
	r.view.Active = next
	for c, via := range r.sessions {
		if via != next {
			c.Close()
		}
	}
}

type counter struct {
	w io.Writer
	n *atomic.Uint64
}

func (w counter) Write(b []byte) (int, error) {
	n, err := w.w.Write(b)
	w.n.Add(uint64(n))
	return n, err
}
func (r *route) serve(down net.Conn) {
	defer down.Close()
	v := r.snapshot()
	if v.Active == "" {
		r.probe(false)
		v = r.snapshot()
	}
	first := v.Active
	if first == "" {
		first = "auto"
	}
	names := []string{first}
	if v.Mode != "auto" && v.Mode != "no-direct" {
		if first == "auto" {
			names = append(names, "relay")
		} else {
			names = append(names, "auto")
		}
	}
	addr := net.JoinHostPort(v.Target, strconv.Itoa(v.Port))
	var up net.Conn
	var chosen string
	for _, name := range names {
		if r.ctx.Err() != nil {
			return
		}
		ctx, cancel := context.WithTimeout(r.ctx, 9*time.Second)
		c, err := r.workers[name].Dial(ctx, addr)
		cancel()
		if err == nil {
			chosen = name
			up = c
			break
		}
	}
	r.mu.Lock()
	if up == nil {
		r.view.Reason = fmt.Sprintf("TCP %d 连接失败，检查服务与授权", v.Port)
		r.mu.Unlock()
		return
	}
	defer up.Close()
	if r.ctx.Err() != nil || r.view.Active != v.Active && r.view.Active != chosen {
		r.mu.Unlock()
		return
	}
	if chosen != first {
		r.hold = time.Now().Add(45 * time.Second)
		r.view.Reason = "首选通道 TCP 连接失败，已回退"
		r.switchLocked(chosen)
	} else {
		r.view.Active = chosen
	}
	r.sessions[down] = chosen
	r.mu.Unlock()
	defer func() { r.mu.Lock(); delete(r.sessions, down); r.mu.Unlock() }()
	stop := context.AfterFunc(r.ctx, func() { up.Close(); down.Close() })
	defer stop()
	done := make(chan struct{}, 2)
	copyDir := func(dst, src net.Conn, n *atomic.Uint64) {
		_, err := io.Copy(counter{dst, n}, src)
		half, ok := dst.(interface{ CloseWrite() error })
		if err != nil || !ok || half.CloseWrite() != nil {
			up.Close()
			down.Close()
		}
		done <- struct{}{}
	}
	go copyDir(up, down, &r.tx)
	go copyDir(down, up, &r.rx)
	<-done
	<-done
}
