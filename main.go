package main

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

//go:embed web/index.html
var page []byte

func jsonReply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}
func (c *controller) handler(password string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(page)
	})
	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, r *http.Request) { jsonReply(w, 200, c.state(r.Context())) })
	respond := func(w http.ResponseWriter, id string, err error) {
		if err != nil {
			jsonReply(w, 400, map[string]string{"error": err.Error()})
			return
		}
		jsonReply(w, 200, map[string]string{"id": id})
	}
	mux.HandleFunc("POST /api/routes", func(w http.ResponseWriter, r *http.Request) {
		var rule Rule
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
		dec.DisallowUnknownFields()
		if dec.Decode(&rule) != nil || dec.Decode(new(any)) != io.EOF {
			respond(w, "", errors.New("配置格式错误"))
			return
		}
		id, err := c.apply(rule, false, false)
		respond(w, id, err)
	})
	mux.HandleFunc("DELETE /api/routes/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := c.apply(Rule{ID: r.PathValue("id")}, true, false)
		respond(w, id, err)
	})
	mux.HandleFunc("POST /api/routes/{id}/speed/{channel}", c.speedTest)
	mux.HandleFunc("POST /api/routes/{id}/probe", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		c.mu.Lock()
		e, ok := c.entries[id]
		c.mu.Unlock()
		if !ok {
			respond(w, "", errors.New("路由不存在"))
			return
		}
		if !e.snapshot().Enabled {
			respond(w, "", errors.New("请先启用路由"))
			return
		}
		e.probe(true)
		respond(w, id, nil)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("Content-Security-Policy", "default-src 'none'; connect-src 'self'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Content-Type-Options", "nosniff")
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil || host != "127.0.0.1" && host != "localhost" && host != "::1" {
			http.Error(w, "localhost only", 403)
			return
		}
		// Container liveness should not require a password or a logged-in node.
		if r.URL.Path == "/healthz" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			if r.Method == http.MethodGet {
				io.WriteString(w, "ok\n")
			}
			return
		}
		if password != "" {
			user, pw, ok := r.BasicAuth()
			if !ok || user != "admin" || subtle.ConstantTimeCompare([]byte(pw), []byte(password)) != 1 {
				h.Set("WWW-Authenticate", `Basic realm="RelayPilot"`)
				http.Error(w, "login required", 401)
				return
			}
		}
		if r.Method != "GET" && r.Method != "HEAD" {
			if subtle.ConstantTimeCompare([]byte(c.csrf), []byte(r.Header.Get("X-CSRF-Token"))) != 1 ||
				r.Header.Get("Origin") != "" && r.Header.Get("Origin") != "http://"+r.Host {
				jsonReply(w, 403, map[string]string{"error": "请在本机刷新页面后重试"})
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}

func demoDefault() (bool, error) {
	value := strings.TrimSpace(os.Getenv("RELAYPILOT_DEMO"))
	if value == "" {
		return false, nil
	}
	enabled, err := strconv.ParseBool(value)
	if err != nil {
		return false, errors.New("RELAYPILOT_DEMO must be true or false")
	}
	return enabled, nil
}

func run() error {
	demoEnv, err := demoDefault()
	if err != nil {
		return err
	}
	root, err := os.UserConfigDir()
	if err != nil {
		root = "."
	}
	speedHost := flag.String("speed-server", "", "run a temporary throughput receiver on this device’s Tailscale IPv4 (TCP 18788)")
	worker := flag.Bool("worker", false, "internal tsnet subprocess")
	dir := flag.String("dir", filepath.Join(root, "relaypilot"), "private state directory")
	hostname := flag.String("hostname", "relaypilot", "node name prefix")
	demo := flag.Bool("demo", demoEnv, "show simulated peers without any tailnet or TCP connections (env RELAYPILOT_DEMO)")
	container := flag.Bool("container", false, "publish HTTP inside the container; map the UI to host loopback only")
	host := flag.String("listen-host", "127.0.0.1", "IPv4 address for TCP forwarding listeners")
	interval := flag.Duration("interval", 15*time.Second, "path check interval (3s to 10m)")
	flag.Parse()
	if *speedHost != "" {
		return runSpeedServer(*speedHost)
	}
	if *worker {
		return runWorker(*dir, *hostname)
	}
	if ip, err := netip.ParseAddr(*host); err != nil || !ip.Is4() {
		return errors.New("invalid IPv4 listener address")
	}
	if *interval < 3*time.Second || *interval > 10*time.Minute {
		return errors.New("interval out of range")
	}
	var password string
	if f := os.Getenv("RELAYPILOT_PASSWORD_FILE"); f != "" {
		raw, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		password = strings.TrimSpace(string(raw))
		if len(password) < 12 {
			return errors.New("admin password must be at least 12 bytes")
		}
	}
	webHost := "127.0.0.1"
	if *container {
		webHost = "0.0.0.0"
	}
	ln, err := net.Listen("tcp4", webHost+":18787")
	if err != nil {
		return err
	}
	defer ln.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	workers := map[string]channel{}
	for _, name := range []string{"auto", "relay"} {
		if *demo {
			workers[name] = demoChannel{relay: name == "relay"}
			continue
		}
		if err := os.MkdirAll(*dir, 0700); err != nil {
			return err
		}
		w, err := startWorker(ctx, filepath.Join(*dir, name), *hostname+"-"+name, name == "relay")
		if err != nil {
			return err
		}
		defer w.Close()
		workers[name] = w
	}
	c := newController(ctx, *dir, *host, *demo, *interval, workers)
	defer c.close()
	if err := c.load(); err != nil {
		return fmt.Errorf("load routes: %w", err)
	}
	s := &http.Server{Handler: c.handler(password), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 20 * time.Second, IdleTimeout: 30 * time.Second}
	go func() { <-ctx.Done(); s.Close() }()
	log.Printf("RelayPilot http://127.0.0.1:18787/ (demo=%v)", *demo)
	if err = s.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
