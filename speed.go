package main

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"slices"
	"syscall"
	"time"

	"tailscale.com/client/local"
)

const (
	speedPort   = "18788"
	speedBytes  = 16 << 20
	speedWindow = 3 * time.Second
	speedHello  = "RelayPilot/1 test\n"
	speedReady  = "RelayPilot/1 ready\n"
)

type speedResult struct {
	UploadMbps    float64 `json:"uploadMbps"`
	DownloadMbps  float64 `json:"downloadMbps"`
	UploadBytes   int64   `json:"uploadBytes"`
	DownloadBytes int64   `json:"downloadBytes"`
	Before        string  `json:"before"`
	After         string  `json:"after"`
}

// Only the explicit CLI flag starts a receiver. Verify the address against
// tailscaled since other interfaces can also have an address in 100.64/10.
func runSpeedServer(host string) error {
	ip, err := netip.ParseAddr(host)
	if err != nil || !workerTarget(ip) {
		return errors.New("请指定本机的 Tailscale IPv4 地址")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	check, cancel := context.WithTimeout(ctx, 5*time.Second)
	st, err := local.StatusWithoutPeers(check)
	cancel()
	if err != nil || st == nil || st.BackendState != "Running" || !slices.Contains(st.TailscaleIPs, ip) {
		return errors.New("请确认本机 Tailscale 已连接，且地址属于本机")
	}
	ln, err := net.Listen("tcp4", net.JoinHostPort(host, speedPort))
	if err != nil {
		return err
	}
	log.Printf("测速接收端 %s，5 分钟后自动停止，可按 Ctrl+C 提前关闭", ln.Addr())
	ctx, cancel = context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	return serveSpeed(ctx, ln)
}

// Serial execution avoids contention between measurements.
func serveSpeed(ctx context.Context, ln net.Listener) error {
	defer ln.Close()
	stop := context.AfterFunc(ctx, func() { ln.Close() })
	defer stop()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		peer, err := netip.ParseAddrPort(conn.RemoteAddr().String())
		if err == nil && workerTarget(peer.Addr().Unmap()) {
			closeOnCancel := context.AfterFunc(ctx, func() { conn.Close() })
			speedReceiver(conn)
			closeOnCancel()
		}
		conn.Close()
	}
}

func expectSpeed(conn net.Conn, want string) bool {
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	b := make([]byte, len(want))
	_, err := io.ReadFull(conn, b)
	return err == nil && string(b) == want
}

// A write may complete into a local TCP buffer long before bytes arrive.
// Only count payload delivered to the receiver during its timed window.
func sendSpeed(conn net.Conn) (int64, error) {
	conn.SetWriteDeadline(time.Now().Add(speedWindow))
	var block [32 << 10]byte
	var sent int64
	for sent < speedBytes {
		n, err := conn.Write(block[:])
		sent += int64(n)
		if timeout, ok := err.(net.Error); ok && timeout.Timeout() && sent > 0 {
			break
		}
		if err != nil {
			return sent, err
		}
	}
	return sent, nil
}

func receiveSpeed(conn net.Conn) (int64, time.Duration, error) {
	// Start timing when the stream arrives to exclude the handshake RTT.
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	var first [1]byte
	if _, err := io.ReadFull(conn, first[:]); err != nil {
		return 0, 0, err
	}
	start := time.Now()
	conn.SetReadDeadline(start.Add(speedWindow))
	n, err := io.CopyN(io.Discard, conn, speedBytes-1)
	elapsed := time.Since(start)
	if timeout, ok := err.(net.Error); ok && timeout.Timeout() && n > 0 {
		err = nil
	}
	return n + 1, elapsed, err
}

func speedReceiver(conn net.Conn) {
	if !expectSpeed(conn, speedHello) {
		return
	}
	conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.WriteString(conn, speedReady); err != nil {
		return
	}
	n, elapsed, err := receiveSpeed(conn)
	if err != nil {
		return
	}
	conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	if binary.Write(conn, binary.BigEndian, [2]int64{n, int64(elapsed)}) != nil {
		return
	}
	if _, err := sendSpeed(conn); err != nil {
		return
	}
	// Drain queued upload bytes until the client closes. An early close
	// with unread input could reset TCP before the download is delivered.
	conn.SetReadDeadline(time.Now().Add(4 * time.Second))
	io.CopyN(io.Discard, conn, speedBytes-n+1)
}

func measureSpeed(ctx context.Context, worker channel, host string) (speedResult, error) {
	var result speedResult
	dial, cancel := context.WithTimeout(ctx, 4*time.Second)
	conn, err := worker.Dial(dial, net.JoinHostPort(host, speedPort))
	cancel()
	if err != nil {
		return result, errors.New("无法连接测速接收端，请确认对端已启动并允许 TCP 18788")
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.WriteString(conn, speedHello); err != nil || !expectSpeed(conn, speedReady) {
		return result, errors.New("测速握手失败，请检查接收端版本或稍后重试")
	}
	sent, err := sendSpeed(conn)
	if err != nil {
		return result, errors.New("上传测速中断")
	}
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var report [2]int64
	if binary.Read(conn, binary.BigEndian, &report) != nil || report[0] <= 0 || report[0] > sent || report[1] <= 0 {
		return result, errors.New("未收到有效的上传测速结果")
	}
	n, elapsed, err := receiveSpeed(conn)
	if err != nil || elapsed <= 0 {
		return result, errors.New("下载测速中断")
	}
	result.UploadBytes = report[0]
	result.UploadMbps = float64(report[0]) * 8e-6 / time.Duration(report[1]).Seconds()
	result.DownloadBytes = n
	result.DownloadMbps = float64(n) * 8e-6 / elapsed.Seconds()
	return result, nil
}

func (c *controller) speedTest(w http.ResponseWriter, r *http.Request) {
	fail := func(code int, msg string) { jsonReply(w, code, map[string]string{"error": msg}) }
	if c.demo {
		fail(400, "演示模式无法测速")
		return
	}
	name := r.PathValue("channel")
	if name != "relay" && name != "auto" {
		fail(400, "测速通道无效")
		return
	}
	c.mu.Lock()
	e, ok := c.entries[r.PathValue("id")]
	c.mu.Unlock()
	if !ok {
		fail(404, "路由不存在")
		return
	}
	v := e.snapshot()
	if !v.Enabled {
		fail(400, "请先启用路由")
		return
	}
	if !c.speedMu.TryLock() {
		fail(409, "已有测速任务，请稍后重试")
		return
	}
	defer c.speedMu.Unlock()

	ctx, cancel := context.WithTimeout(r.Context(), 18*time.Second)
	defer cancel()
	stop := context.AfterFunc(e.ctx, cancel)
	defer stop()
	worker := c.workers[name]
	probe := func() string {
		q, done := context.WithTimeout(ctx, 2*time.Second)
		defer done()
		p, err := worker.Probe(q, v.Target)
		if err != nil || p.Path == "" {
			return "unknown"
		}
		return p.Path
	}
	before := probe()
	result, err := measureSpeed(ctx, worker, v.Target)
	if err == nil {
		result.Before = before
		result.After = probe()
	}
	switch {
	case e.ctx.Err() != nil:
		fail(409, "路由已更改，测速已取消")
	case ctx.Err() != nil:
		fail(504, "测速超时或已取消")
	case err != nil:
		fail(502, err.Error())
	default:
		jsonReply(w, 200, result)
	}
}
