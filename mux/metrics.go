package main

import (
	"fmt"
	"net/http"
	"sync/atomic"
	"time"
)

type metrics struct {
	start time.Time

	connActive  atomic.Int64
	connTotal   atomic.Int64
	reqTotal    atomic.Int64
	reqSplit    atomic.Int64
	countTotal  atomic.Int64
	evRecent    atomic.Int64
	evHist      atomic.Int64
	evSkipped   atomic.Int64
	histDown    atomic.Int64
	oldRejected atomic.Int64
	k5Queued    atomic.Int64
	k5Applied   atomic.Int64
	upErr       atomic.Int64
	histSkipped atomic.Int64
	boundary    atomic.Int64
}

func newMetrics() *metrics { return &metrics{start: time.Now()} }

func (m *metrics) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	write := func(name, help, typ string, v int64) {
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n%s %d\n", name, help, name, typ, name, v)
	}
	write("relaymux_connections_active", "Active client websocket connections", "gauge", m.connActive.Load())
	write("relaymux_connections_total", "Accepted client websocket connections", "counter", m.connTotal.Load())
	write("relaymux_req_total", "Client REQ messages", "counter", m.reqTotal.Load())
	write("relaymux_req_split_total", "REQs with at least one spanning filter", "counter", m.reqSplit.Load())
	write("relaymux_count_total", "Client COUNT messages", "counter", m.countTotal.Load())
	write("relaymux_events_recent_total", "EVENT messages forwarded from recent", "counter", m.evRecent.Load())
	write("relaymux_events_hist_total", "EVENT messages forwarded from historical", "counter", m.evHist.Load())
	write("relaymux_events_skipped_total", "EVENTs skipped by dedupe/limit/tombstone", "counter", m.evSkipped.Load())
	write("relaymux_hist_unavailable_total", "Times historical was unavailable for a query", "counter", m.histDown.Load())
	write("relaymux_hist_skipped_total", "Historical queries skipped because recent filled the cap", "counter", m.histSkipped.Load())
	write("relaymux_old_event_rejected_total", "Normal EVENTs rejected for being older than the write floor", "counter", m.oldRejected.Load())
	write("relaymux_kind5_queued_total", "Kind-5 deletion targets queued for historical", "counter", m.k5Queued.Load())
	write("relaymux_kind5_applied_total", "Kind-5 deletion batches applied by janitor", "counter", m.k5Applied.Load())
	write("relaymux_upstream_errors_total", "Upstream connection/read/write errors", "counter", m.upErr.Load())
	write("relaymux_boundary_read_timestamp", "Current read boundary", "gauge", m.boundary.Load())
	write("relaymux_uptime_seconds", "Process uptime", "gauge", int64(time.Since(m.start).Seconds()))
}
