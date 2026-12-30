package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

type Node struct {
	Name     string `json:"name"`
	IP       string `json:"ip"`
	State    string `json:"state"`
	LoginURL string `json:"loginUrl"`
}
type Probe struct {
	Path string  `json:"path"`
	MS   float64 `json:"ms"`
	Via  string  `json:"via"`
}
type channel interface {
	Status(context.Context) (Node, error)
	Probe(context.Context, string) (Probe, error)
	Dial(context.Context, string) (net.Conn, error)
}

func randomID() string {
	var buf [24]byte
	rand.Read(buf[:])
	return hex.EncodeToString(buf[:])
}

type workerClient struct {
	addr, token string
	client      http.Client
	stdin       io.WriteCloser
	cmd         *exec.Cmd
	done        chan error
}

var workerExecutable, _ = os.Executable()

func startWorker(ctx context.Context, dir, hostname string, relay bool) (*workerClient, error) {
	w := &workerClient{token: randomID(), done: make(chan error, 1), client: http.Client{
		Transport: &http.Transport{IdleConnTimeout: 30 * time.Second}, Timeout: 5 * time.Second,
	}}
	key := "RELAYPILOT_AUTO_KEY_FILE"
	if relay {
		key = "RELAYPILOT_RELAY_KEY_FILE"
	}
	cmd := exec.Command(workerExecutable, "--worker", "--dir", dir, "--hostname", hostname)
	w.cmd = cmd
	for _, v := range os.Environ() {
		k, _, _ := strings.Cut(v, "=")
		switch strings.ToUpper(k) {
		case "RELAYPILOT_AUTO_KEY_FILE", "RELAYPILOT_RELAY_KEY_FILE", "TS_DEBUG_NEVER_DIRECT_UDP", "TS_DEBUG_ALWAYS_USE_DERP", "TS_AUTHKEY", "TS_AUTH_KEY", "TS_CLIENT_SECRET", "TS_ID_TOKEN", "TS_CLIENT_ID", "TS_AUDIENCE", "RELAYPILOT_WORKER_TOKEN", "RELAYPILOT_AUTHKEY_FILE":
			continue
		}
		cmd.Env = append(cmd.Env, v)
	}
	cmd.Env = append(cmd.Env, "RELAYPILOT_WORKER_TOKEN="+w.token, "RELAYPILOT_AUTHKEY_FILE="+os.Getenv(key), "TS_DEBUG_NEVER_DIRECT_UDP="+strconv.FormatBool(relay))
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	w.stdin = stdin
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	hello := make(chan string, 1)
	go func() {
		buf := bufio.NewReader(stdout)
		line, _ := buf.ReadString('\n')
		hello <- strings.TrimSpace(line)
		io.Copy(io.Discard, buf)
		w.done <- cmd.Wait()
	}()
	select {
	case a := <-hello:
		host, _, err := net.SplitHostPort(a)
		if err == nil && host == "127.0.0.1" {
			w.addr = a
			return w, nil
		}
	case <-time.After(10 * time.Second):
	case <-ctx.Done():
	}
	w.Close()
	return nil, errors.New("worker failed during startup")
}

func (w *workerClient) Close() error {
	w.client.CloseIdleConnections()
	w.stdin.Close()
	select {
	case err := <-w.done:
		return err
	case <-time.After(9 * time.Second):
		w.cmd.Process.Kill()
		return <-w.done
	}
}

func (w *workerClient) get(ctx context.Context, path string, v any) error {
	req, err := http.NewRequestWithContext(ctx, "GET", "http://"+w.addr+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+w.token)
	res, err := w.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return errors.New(res.Status)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(v)
}
func (w *workerClient) Status(ctx context.Context) (n Node, err error) {
	err = w.get(ctx, "/status", &n)
	return
}
func (w *workerClient) Probe(ctx context.Context, ip string) (p Probe, err error) {
	err = w.get(ctx, "/probe?ip="+url.QueryEscape(ip), &p)
	return
}

type tunnel struct {
	net.Conn
	reader *bufio.Reader
}

func (t *tunnel) Read(p []byte) (int, error) { return t.reader.Read(p) }
func (t *tunnel) CloseWrite() error          { return t.Conn.(*net.TCPConn).CloseWrite() }

func (w *workerClient) Dial(ctx context.Context, addr string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp4", w.addr)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	conn.SetDeadline(deadline)
	_, err = fmt.Fprintf(conn, "CONNECT /dial?addr=%s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\n\r\n", url.QueryEscape(addr), w.addr, w.token)
	if err != nil {
		conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: "CONNECT"})
	if err != nil {
		conn.Close()
		return nil, err
	}
	if resp.StatusCode != 200 {
		conn.Close()
		return nil, errors.New(resp.Status)
	}
	if !stop() {
		conn.Close()
		return nil, ctx.Err()
	}
	conn.SetDeadline(time.Time{})
	return &tunnel{conn, br}, nil
}
