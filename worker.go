package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"tailscale.com/client/local"
	"tailscale.com/envknob"
	"tailscale.com/tailcfg"
	"tailscale.com/tsnet"
)

// One process per identity. magicsock reads TS_DEBUG_NEVER_DIRECT_UDP
// during package initialization, before runWorker is called.
type workerNode struct {
	server *tsnet.Server
	client *local.Client
}

type workerAPI struct {
	name   string
	auth   []byte
	node   atomic.Pointer[workerNode]
	failed atomic.Bool
}

func runWorker(dir, hostname string) error {
	token := os.Getenv("RELAYPILOT_WORKER_TOKEN")
	if token == "" || dir == "" || hostname == "" {
		return errors.New("missing worker token, state directory or hostname")
	}
	// An ambient CLI credential must not silently enroll both identities.
	for _, k := range []string{"RELAYPILOT_WORKER_TOKEN", "TS_AUTHKEY", "TS_AUTH_KEY", "TS_CONTROL_URL",
		"TS_CLIENT_SECRET", "TS_CLIENT_ID", "TS_ID_TOKEN", "TS_AUDIENCE"} {
		os.Unsetenv(k)
	}
	control := strings.TrimSpace(os.Getenv("RELAYPILOT_CONTROL_URL"))
	if control != "" {
		u, err := url.Parse(control)
		if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
			return errors.New("invalid RELAYPILOT_CONTROL_URL")
		}
		envknob.SetNoLogsNoSupport()
		envknob.Setenv("TS_DISABLE_PORTMAPPER", "1")
		if ip, _ := netip.ParseAddr(u.Hostname()); ip.IsLoopback() || u.Hostname() == "localhost" {
			// In a loopback-only test, keep control active without an uplink.
			envknob.Setenv("TS_ASSUME_NETWORK_UP_FOR_TEST", "1")
			envknob.Setenv("TS_NETCHECK_GENERATE_204_URL", u.JoinPath("generate_204").String())
		}
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer ln.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	api := &workerAPI{name: hostname, auth: []byte("Bearer " + token)}
	srv := &http.Server{
		Handler:           api,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    8192,
	}
	if _, err := fmt.Fprintln(os.Stdout, ln.Addr()); err != nil {
		return err
	}
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		stop()
	}()
	done := make(chan struct{})
	go func() {
		defer close(done)
		api.start(ctx, dir, os.Getenv("RELAYPILOT_AUTHKEY_FILE"), control)
	}()
	go func() {
		<-ctx.Done()
		srv.Close()
	}()
	err = srv.Serve(ln)
	stop()
	// Bound shutdown even when an underlying service cannot flush its logs.
	select {
	case <-done:
	case <-time.After(7 * time.Second):
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (w *workerAPI) start(ctx context.Context, dir, keyFile, control string) {
	for ctx.Err() == nil {
		var key []byte
		var err error
		if keyFile != "" {
			key, err = os.ReadFile(keyFile)
		}
		if err == nil || errors.Is(err, os.ErrNotExist) {
			s := &tsnet.Server{
				Dir: dir, Hostname: w.name, AuthKey: strings.TrimSpace(string(key)), ControlURL: control,
				// Auth URLs are sensitive. Expose them only through /status.
				UserLogf: func(string, ...any) {},
			}
			// LocalClient starts enrollment, but unlike Up it doesn't wait for
			// interactive login. The controller can poll the login URL meanwhile.
			lc, startErr := s.LocalClient()
			if startErr == nil {
				w.node.Store(&workerNode{s, lc})
				<-ctx.Done()
				w.node.Store(nil)
				s.Close()
				return
			}
			s.Close()
		}
		// A failed Start is cached on the server. Retry with a fresh instance.
		if !w.failed.Swap(true) {
			log.Printf("%s: unable to initialize tsnet; check state directory and enrollment file; retrying", w.name)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

func (w *workerAPI) ServeHTTP(out http.ResponseWriter, req *http.Request) {
	out.Header().Set("Cache-Control", "no-store")
	if subtle.ConstantTimeCompare([]byte(req.Header.Get("Authorization")), w.auth) != 1 {
		http.Error(out, "unauthorized", http.StatusUnauthorized)
		return
	}
	query := req.URL.Query()
	n := w.node.Load()
	switch {
	case req.Method == "GET" && req.URL.Path == "/status":
		state := Node{Name: w.name, State: "Starting"}
		if n != nil {
			ctx, cancel := context.WithTimeout(req.Context(), 2*time.Second)
			defer cancel()
			st, err := n.client.StatusWithoutPeers(ctx)
			if err != nil {
				state.State = "Error"
			} else {
				state.State = st.BackendState
				if state.State != "Running" {
					state.LoginURL = st.AuthURL
				}
				for _, ip := range st.TailscaleIPs {
					if ip.Is4() {
						state.IP = ip.String()
						break
					}
				}
			}
		} else if w.failed.Load() {
			state.State = "Error"
		}
		out.Header().Set("Content-Type", "application/json")
		json.NewEncoder(out).Encode(state)
	case req.Method == "GET" && req.URL.Path == "/probe":
		ip, err := netip.ParseAddr(query.Get("ip"))
		if err != nil || !workerTarget(ip) {
			http.Error(out, "invalid IP", http.StatusBadRequest)
			return
		}
		result := Probe{Path: "unknown"}
		if n != nil {
			result = n.probe(req.Context(), ip)
		}
		out.Header().Set("Content-Type", "application/json")
		json.NewEncoder(out).Encode(result)
	case req.Method == "CONNECT" && req.URL.Path == "/dial":
		dst, err := netip.ParseAddrPort(query.Get("addr"))
		if err != nil || !workerTarget(dst.Addr()) || dst.Port() == 0 {
			http.Error(out, "invalid target", http.StatusBadRequest)
			return
		}
		if n == nil {
			http.Error(out, "worker not ready", http.StatusServiceUnavailable)
			return
		}
		n.dial(out, req, dst)
	default:
		http.NotFound(out, req)
	}
}

func workerTarget(ip netip.Addr) bool {
	return netip.MustParsePrefix("100.64.0.0/10").Contains(ip) && ip != netip.MustParseAddr("100.100.100.100")
}

// tsnet.Dial can also dial non-tailnet addresses. Restrict forwarding to
// an exact node IP from this particular worker's current network map.
func (n *workerNode) knownPeer(ctx context.Context, ip netip.Addr) bool {
	st, err := n.client.Status(ctx)
	if err != nil || st.BackendState != "Running" {
		return false
	}
	for _, peer := range st.Peer {
		if peer != nil && slices.Contains(peer.TailscaleIPs, ip) {
			return true
		}
	}
	return false
}

func (n *workerNode) probe(parent context.Context, ip netip.Addr) Probe {
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()
	if !n.knownPeer(ctx, ip) {
		return Probe{Path: "unknown"}
	}
	pr, err := n.client.Ping(ctx, ip, tailcfg.PingDisco)
	if err != nil || pr == nil || pr.Err != "" {
		return Probe{Path: "offline"}
	}
	result := Probe{MS: pr.LatencySeconds * 1000}
	switch {
	case pr.PeerRelay != "":
		result.Path, result.Via = "peer-relay", pr.PeerRelay
	case pr.DERPRegionID != 0:
		result.Path, result.Via = "derp", pr.DERPRegionCode
	case pr.Endpoint != "":
		result.Path, result.Via = "direct", pr.Endpoint
	default:
		result.Path = "unknown"
	}
	return result
}

func (n *workerNode) dial(out http.ResponseWriter, req *http.Request, dst netip.AddrPort) {
	ctx, cancel := context.WithTimeout(req.Context(), 8*time.Second)
	defer cancel()
	if !n.knownPeer(ctx, dst.Addr()) {
		http.Error(out, "not a known peer", http.StatusForbidden)
		return
	}
	upstream, err := n.server.Dial(ctx, "tcp", dst.String())
	if err != nil {
		http.Error(out, "peer dial failed", http.StatusBadGateway)
		return
	}
	defer upstream.Close()
	downstream, rw, err := http.NewResponseController(out).Hijack()
	if err != nil {
		return
	}
	defer downstream.Close()
	// HTTP server shutdown doesn't close hijacked connections.
	stop := context.AfterFunc(req.Context(), func() {
		downstream.Close()
		upstream.Close()
	})
	defer stop()
	downstream.SetWriteDeadline(time.Now().Add(3 * time.Second))
	if _, err := rw.WriteString("HTTP/1.1 200 OK\r\n\r\n"); err != nil || rw.Flush() != nil {
		return
	}
	downstream.SetDeadline(time.Time{})
	done := make(chan struct{}, 2)
	pump := func(dst net.Conn, src io.Reader) {
		_, err := io.Copy(dst, src)
		if half, ok := dst.(interface{ CloseWrite() error }); err != nil || !ok || half.CloseWrite() != nil {
			downstream.Close()
			upstream.Close()
		}
		done <- struct{}{}
	}
	// The HTTP reader may already hold part of the first tunneled packet.
	go pump(upstream, rw.Reader)
	go pump(downstream, upstream)
	<-done
	<-done
}
