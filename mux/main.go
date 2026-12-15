package main

import (
	"context"
	"flag"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/coder/websocket"
)

type config struct {
	listen              string
	recentURL           string
	histURL             string
	boundaryPath        string
	queuePath           string
	histDir             string
	strfryBin           string
	maxFilterLimit      int64
	maxFilters          int
	maxSeen             int
	maxLiveSeen         int
	maxMessage          int64
	maxFilterBytes      int
	maxTotalFilterBytes int
	maxBuffered         int
	maxBufferedBytes    int64
	maxCountStates      int
	histRetry           time.Duration

	janitor       bool
	janitorEvery  time.Duration
	janitorAck    string
	janitorDryRun bool
	queueCompact  int64
}

type mux struct {
	cfg      config
	boundary *boundaryStore
	queue    *deletionQueue
	metrics  *metrics
	proxy    *httputil.ReverseProxy
}

func main() {
	cfg := parseFlags()
	if cfg.janitor {
		runJanitor(cfg)
		return
	}

	fallback := time.Now().Add(-30 * 24 * time.Hour).Unix()
	b := newBoundaryStore(cfg.boundaryPath, fallback)
	var q *deletionQueue
	var err error
	if !cfg.janitorDryRun {
		q, err = openDeletionQueue(cfg.queuePath)
		if err != nil {
			log.Fatalf("deletion queue: %v", err)
		}
		defer q.Close()
	} else {
		q, _ = openDeletionQueue("")
	}

	m := &mux{
		cfg: cfg, boundary: b, queue: q, metrics: newMetrics(),
		proxy: makeProxy(cfg.recentURL),
	}
	m.metrics.boundary.Store(b.getRead())

	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for range t.C {
			m.metrics.boundary.Store(b.getRead())
		}
	}()

	srv := &http.Server{
		Addr:              cfg.listen,
		Handler:           m,
		ReadHeaderTimeout: 10 * time.Second,
	}

	errc := make(chan error, 1)
	go func() {
		log.Printf("relaymux listening on %s (recent=%s hist=%q)", cfg.listen, cfg.recentURL, cfg.histURL)
		errc <- srv.ListenAndServe()
	}()

	sigc := make(chan os.Signal, 1)
	signal.Notify(sigc, syscall.SIGINT, syscall.SIGTERM)
	select {
	case err := <-errc:
		if err != nil && err != http.ErrServerClosed {
			log.Fatalf("http: %v", err)
		}
	case sig := <-sigc:
		log.Printf("shutting down: %v", sig)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = srv.Shutdown(ctx)
		cancel()
	}
}

func (m *mux) maxBufferedEvents() int {
	if m.cfg.maxBuffered > 0 {
		return m.cfg.maxBuffered
	}
	return 10000
}

func (m *mux) readLimit() int64 {
	if m.cfg.maxMessage > 0 {
		return m.cfg.maxMessage
	}
	return 1 << 20
}

func (m *mux) maxTotalFilterBytesLimit() int {
	if m.cfg.maxTotalFilterBytes > 0 {
		return m.cfg.maxTotalFilterBytes
	}
	return 4 << 20
}

func (m *mux) maxBufferedBytesLimit() int64 {
	if m.cfg.maxBufferedBytes > 0 {
		return m.cfg.maxBufferedBytes
	}
	return 16 << 20
}

func (m *mux) maxCountStatesLimit() int {
	if m.cfg.maxCountStates > 0 {
		return m.cfg.maxCountStates
	}
	return 200
}

// localControlRequest is true only for direct loopback callers that did
// not come through nginx (nginx always overwrites X-Real-IP with the
// real client IP). Public /metrics and /_mux/* are a leak/amplification
// vector, so they are not served through the reverse proxy.
func localControlRequest(r *http.Request) bool {
	if r.Header.Get("X-Real-IP") != "" {
		return false
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (m *mux) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/_mux/metrics" {
		if !localControlRequest(r) {
			http.NotFound(w, r)
			return
		}
		m.metrics.ServeHTTP(w, r)
		return
	}
	if r.URL.Path == "/_mux/debug/goroutines" {
		if !localControlRequest(r) {
			http.NotFound(w, r)
			return
		}
		buf := make([]byte, 1<<20)
		n := runtime.Stack(buf, true)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write(buf[:n])
		return
	}
	if r.URL.Path == "/metrics" && !localControlRequest(r) {
		http.NotFound(w, r)
		return
	}
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		m.handleWebSocket(w, r)
		return
	}
	m.proxy.ServeHTTP(w, r)
}

func (m *mux) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
		CompressionMode:    websocket.CompressionContextTakeover,
	})
	if err != nil {
		log.Printf("ws accept: %v", err)
		return
	}
	ip := r.Header.Get("X-Real-IP")
	if ip == "" {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err == nil {
			ip = host
		} else {
			ip = r.RemoteAddr
		}
	}
	c.SetReadLimit(m.readLimit())
	s := newClientSession(m, c, ip)
	s.run()
}

func makeProxy(raw string) *httputil.ReverseProxy {
	u, err := url.Parse(httpURL(raw))
	if err != nil {
		log.Fatalf("recent url: %v", err)
	}
	p := httputil.NewSingleHostReverseProxy(u)
	// strfry answers some HTTP requests asynchronously on a keepalive
	// channel, which makes Go's transport log the full HTML page as an
	// "Unsolicited response" (attacker-triggerable log spam). Disable
	// keepalives for this small HTTP proxy path.
	if t, ok := http.DefaultTransport.(*http.Transport); ok {
		tr := t.Clone()
		tr.DisableKeepAlives = true
		p.Transport = tr
	}
	orig := p.Director
	p.Director = func(r *http.Request) {
		orig(r)
		r.Host = u.Host
	}
	p.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		log.Printf("recent http proxy: %v", err)
		http.Error(w, "recent relay unavailable", http.StatusBadGateway)
	}
	return p
}

func httpURL(s string) string {
	switch {
	case strings.HasPrefix(s, "ws:"):
		return "http:" + strings.TrimPrefix(s, "ws:")
	case strings.HasPrefix(s, "wss:"):
		return "https:" + strings.TrimPrefix(s, "wss:")
	default:
		return s
	}
}

func parseFlags() config {
	var c config
	flag.StringVar(&c.listen, "listen", "127.0.0.1:7777", "WebSocket/HTTP listen address")
	flag.StringVar(&c.recentURL, "recent", "", "recent strfry URL/address (ws:// or http://)")
	flag.StringVar(&c.histURL, "hist", "", "historical strfry URL/address; empty means recent-only")
	flag.StringVar(&c.boundaryPath, "boundary", "./mux-boundary", "JSON boundary file")
	flag.StringVar(&c.queuePath, "deletion-queue", "./mux-deletions.jsonl", "durable kind-5 target queue")
	flag.StringVar(&c.histDir, "hist-dir", "", "historical strfry working directory (janitor)")
	flag.StringVar(&c.strfryBin, "strfry", "", "strfry binary for janitor deletes")
	flag.Int64Var(&c.maxFilterLimit, "max-filter-limit", 500, "per-filter result cap")
	flag.IntVar(&c.maxFilters, "max-filters", 200, "max filters per REQ/COUNT")
	flag.IntVar(&c.maxSeen, "max-seen", 50000, "per-sub initial dedupe cap")
	flag.IntVar(&c.maxLiveSeen, "max-live-seen", 4096, "per-sub live dedupe cap")
	flag.Int64Var(&c.maxMessage, "max-message-bytes", 1<<20, "max websocket message size (client and upstream)")
	flag.IntVar(&c.maxFilterBytes, "max-filter-bytes", 130000, "max bytes in one forwarded filter")
	flag.IntVar(&c.maxTotalFilterBytes, "max-total-filter-bytes", 4<<20, "max bytes of stored filter JSON per connection")
	flag.IntVar(&c.maxBuffered, "max-buffered-events", 10000, "per-REQ buffered replaceable candidates cap")
	flag.Int64Var(&c.maxBufferedBytes, "max-buffered-bytes", 16<<20, "max buffered event bytes per connection")
	flag.IntVar(&c.maxCountStates, "max-count-states", 200, "max pending COUNT requests per connection")
	flag.DurationVar(&c.histRetry, "hist-retry", 5*time.Second, "historical reconnect backoff")
	flag.BoolVar(&c.janitor, "janitor", false, "run the deletion janitor instead of the mux")
	flag.DurationVar(&c.janitorEvery, "janitor-interval", 30*time.Second, "janitor loop interval")
	flag.StringVar(&c.janitorAck, "janitor-ack", "", "janitor ack offset file (default queue+'.ack')")
	flag.BoolVar(&c.janitorDryRun, "janitor-dry-run", false, "print planned deletes without running strfry")
	flag.Int64Var(&c.queueCompact, "queue-compact-bytes", 16<<20, "compact applied deletion queue above this size (0 disables)")
	flag.Parse()
	if !c.janitor && c.recentURL == "" {
		log.Fatal("--recent is required")
	}
	return c
}
