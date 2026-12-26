package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

type clientSession struct {
	m      *mux
	client *websocket.Conn
	ctx    context.Context
	cancel context.CancelFunc
	ip     string

	writeMu sync.Mutex
	mu      sync.Mutex
	connMu  sync.Mutex

	recent *upstreamConn
	hist   *upstreamConn

	histRetryAt time.Time

	subs        map[string]*upstreamSub // internal id
	clientSubs  map[string]*clientSub
	counts      map[string]*countState
	pendingWrit map[string]*pendingWrite

	nextID uint64
	closed bool

	filterBytes   int
	bufferedBytes int64
}

type upstreamConn struct {
	side string
	conn *websocket.Conn
	mu   sync.Mutex
}

type clientSub struct {
	id            string
	filters       []*filterState
	pending       int
	eoseSent      bool
	live          bool
	hasRecent     bool
	failed        bool
	closed        bool
	buffered      int
	bufferedBytes int64
	filterBytes   int
	spanning      bool

	seenInitial map[string]struct{}
	seenLive    *idCache
	dedupeOff   bool
}

type filterState struct {
	parent        *clientSub
	idx           int
	f             *shardFilter
	raw           json.RawMessage
	rawBytes      int
	bufferedBytes int64

	N int64

	recent *upstreamSub
	hist   *upstreamSub

	recentCount int64
	histCount   int64
	recentEvs   []*eventMeta
	histEvs     []*eventMeta
	buffered    int

	histPossible bool
	histSent     bool
	pendingCount bool
	done         bool
}

type upstreamSub struct {
	id     string
	side   string
	parent *filterState

	count int64
	eose  bool
}

type countState struct {
	clientID string
	recentID string
	histID   string
	pending  int
	sum      int64
	approx   bool
	limited  bool
	done     bool
}

type pendingWrite struct {
	author string
	ids    []string
	addrs  []addrTarget
	raw    json.RawMessage
	at     time.Time
}

const maxPendingWrites = 200

type idCache struct {
	max  int
	seen map[string]struct{}
}

func newIDCache(max int) *idCache {
	return &idCache{max: max, seen: make(map[string]struct{})}
}

func (c *idCache) add(id string) bool {
	if id == "" {
		return false
	}
	if _, ok := c.seen[id]; ok {
		return false
	}
	if len(c.seen) >= c.max {
		// Bounded dedupe: reset rather than grow without bound. Live traffic
		// duplicate windows are short, so this is a rare fallback.
		c.seen = make(map[string]struct{})
	}
	c.seen[id] = struct{}{}
	return true
}

func newClientSession(m *mux, c *websocket.Conn, ip string) *clientSession {
	ctx, cancel := context.WithCancel(context.Background())
	return &clientSession{
		m: m, client: c, ctx: ctx, cancel: cancel, ip: ip,
		subs:        make(map[string]*upstreamSub),
		clientSubs:  make(map[string]*clientSub),
		counts:      make(map[string]*countState),
		pendingWrit: make(map[string]*pendingWrite),
	}
}

func (s *clientSession) nextInternal(prefix string) string {
	n := atomic.AddUint64(&s.nextID, 1)
	return prefix + strconv.FormatUint(n, 10)
}

func (s *clientSession) run() {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("mux: client session panic: %v", r)
			s.cancel()
		}
	}()
	defer s.client.CloseNow()
	defer s.cancel()
	s.m.metrics.connActive.Add(1)
	s.m.metrics.connTotal.Add(1)
	defer s.m.metrics.connActive.Add(-1)

	go s.pingLoop()
	go s.cleanupLoop()
	for {
		typ, data, err := s.client.Read(s.ctx)
		if err != nil {
			s.shutdown()
			return
		}
		if typ != websocket.MessageText {
			continue
		}
		s.handleClient(data)
	}
}

func (s *clientSession) cleanupLoop() {
	t := time.NewTicker(60 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
			s.mu.Lock()
			cutoff := time.Now().Add(-2 * time.Minute)
			for id, pw := range s.pendingWrit {
				if pw.at.Before(cutoff) {
					delete(s.pendingWrit, id)
				}
			}
			s.mu.Unlock()
		}
	}
}

func (s *clientSession) pingLoop() {
	t := time.NewTicker(120 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
			ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
			err := s.client.Ping(ctx)
			cancel()
			if err != nil {
				s.cancel()
				return
			}
		}
	}
}

func (s *clientSession) shutdown() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()
	s.cancel()
	s.connMu.Lock()
	recent, hist := s.recent, s.hist
	s.recent, s.hist = nil, nil
	s.connMu.Unlock()
	if recent != nil {
		_ = recent.conn.CloseNow()
	}
	if hist != nil {
		_ = hist.conn.CloseNow()
	}
}

func (s *clientSession) sendClient(data []byte) {
	if len(data) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, 15*time.Second)
	defer cancel()
	s.writeMu.Lock()
	err := s.client.Write(ctx, websocket.MessageText, data)
	s.writeMu.Unlock()
	if err != nil {
		s.cancel()
	}
}

func (s *clientSession) sendClientJSON(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	s.sendClient(b)
}

func (s *clientSession) getRecentConn() *upstreamConn {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	return s.recent
}

func (s *clientSession) getHistConn() *upstreamConn {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	return s.hist
}

func (s *clientSession) ensureRecent() (*upstreamConn, error) {
	s.connMu.Lock()
	u := s.recent
	s.connMu.Unlock()
	if u != nil {
		return u, nil
	}
	ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, wsURL(s.m.cfg.recentURL), &websocket.DialOptions{
		HTTPHeader:      s.realIPHeader(),
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		s.m.metrics.upErr.Add(1)
		return nil, err
	}
	c.SetReadLimit(s.m.readLimit())
	u = &upstreamConn{side: "recent", conn: c}
	s.connMu.Lock()
	if s.recent != nil {
		old := s.recent
		s.connMu.Unlock()
		_ = c.CloseNow()
		return old, nil
	}
	s.recent = u
	s.connMu.Unlock()
	go s.readUpstream(u)
	return u, nil
}

func (s *clientSession) ensureHist() (*upstreamConn, error) {
	if s.m.cfg.histURL == "" {
		return nil, errors.New("historical shard not configured")
	}
	s.connMu.Lock()
	u := s.hist
	wait := time.Until(s.histRetryAt)
	s.connMu.Unlock()
	if u != nil {
		return u, nil
	}
	if wait > 0 {
		time.Sleep(wait)
	}
	ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, wsURL(s.m.cfg.histURL), &websocket.DialOptions{
		HTTPHeader:      s.realIPHeader(),
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		s.m.metrics.histDown.Add(1)
		s.m.metrics.upErr.Add(1)
		s.connMu.Lock()
		s.histRetryAt = time.Now().Add(s.m.cfg.histRetry)
		s.connMu.Unlock()
		return nil, err
	}
	c.SetReadLimit(s.m.readLimit())
	u = &upstreamConn{side: "hist", conn: c}
	s.connMu.Lock()
	if s.hist != nil {
		old := s.hist
		s.connMu.Unlock()
		_ = c.CloseNow()
		return old, nil
	}
	s.hist = u
	s.histRetryAt = time.Time{}
	s.connMu.Unlock()
	go s.readUpstream(u)
	return u, nil
}

func (s *clientSession) realIPHeader() map[string][]string {
	if s.ip == "" {
		return nil
	}
	return map[string][]string{"X-Real-IP": {s.ip}}
}

func wsURL(u string) string {
	switch {
	case len(u) >= 5 && u[:5] == "http:":
		return "ws:" + u[5:]
	case len(u) >= 6 && u[:6] == "https:":
		return "wss:" + u[6:]
	default:
		return u
	}
}

func (u *upstreamConn) send(data []byte) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return u.conn.Write(ctx, websocket.MessageText, data)
}

func (s *clientSession) readUpstream(u *upstreamConn) {
	defer func() {
		if r := recover(); r != nil {
			// A parser/library panic in this goroutine would otherwise take
			// down the whole relay. Drop this client session instead.
			log.Printf("mux: upstream reader panic (side=%s): %v", u.side, r)
			s.m.metrics.upErr.Add(1)
			_ = u.conn.CloseNow()
			s.cancel()
		}
	}()
	for {
		typ, data, err := u.conn.Read(s.ctx)
		if err != nil {
			s.m.metrics.upErr.Add(1)
			s.upstreamGone(u)
			return
		}
		if typ != websocket.MessageText {
			continue
		}
		s.dispatchUpstream(u.side, data)
	}
}

func (s *clientSession) upstreamGone(u *upstreamConn) {
	_ = u.conn.CloseNow()
	s.connMu.Lock()
	if u.side == "recent" && s.recent == u {
		s.recent = nil
	}
	if u.side == "hist" && s.hist == u {
		s.hist = nil
	}
	s.connMu.Unlock()
	s.mu.Lock()
	// Close every pending sub on that side. Recent loss is fatal for the
	// session; historical loss degrades to recent-only.
	subs := make([]*upstreamSub, 0)
	for _, sub := range s.subs {
		if sub.side == u.side {
			subs = append(subs, sub)
		}
	}
	s.mu.Unlock()

	if u.side == "recent" {
		s.cancel()
		return
	}
	for _, sub := range subs {
		s.mu.Lock()
		s.finishFilter(sub.parent)
		s.mu.Unlock()
	}
}

func (s *clientSession) dispatchUpstream(side string, data []byte) {
	var arr []json.RawMessage
	if err := json.Unmarshal(data, &arr); err != nil || len(arr) < 2 {
		return
	}
	cmd, _ := rawString(arr[0])
	switch cmd {
	case "EVENT":
		if len(arr) < 3 {
			return
		}
		id, _ := rawString(arr[1])
		s.mu.Lock()
		sub := s.subs[id]
		if sub == nil {
			s.mu.Unlock()
			return
		}
		ev, err := parseEvent(arr[2])
		if err != nil {
			s.mu.Unlock()
			return
		}
		s.handleUpstreamEvent(sub, ev)
		s.mu.Unlock()
	case "EOSE":
		id, _ := rawString(arr[1])
		s.mu.Lock()
		sub := s.subs[id]
		if sub != nil {
			sub.eose = true
			s.handleUpstreamEOSE(sub)
		}
		s.mu.Unlock()
	case "COUNT":
		id, _ := rawString(arr[1])
		s.handleUpstreamCount(id, arr)
	case "OK":
		s.handleUpstreamOK(side, arr)
	case "CLOSED":
		s.handleUpstreamClosed(side, arr)
	case "NOTICE", "AUTH":
		if side == "recent" {
			s.sendClient(data)
		}
	default:
		if side == "recent" {
			s.sendClient(data)
		}
	}
}

func (s *clientSession) handleUpstreamEvent(sub *upstreamSub, ev *eventMeta) {
	fs := sub.parent
	cs := fs.parent
	if sub.side == "hist" {
		if sub.eose || fs.done {
			return
		}
		if s.m.queue.Tombstoned(ev) {
			s.m.metrics.evSkipped.Add(1)
			return
		}
		fs.histCount++
		if fs.f.replaceable {
			s.bufferFilterEvent(cs, fs, ev, "hist")
		} else {
			s.forwardInitial(fs, ev, "hist")
		}
		return
	}

	// Recent.
	if sub.eose {
		// Live event; limits and initial caps do not apply.
		s.forwardLive(cs, ev)
		return
	}
	fs.recentCount++
	if fs.f.replaceable {
		s.bufferFilterEvent(cs, fs, ev, "recent")
	} else {
		s.forwardInitial(fs, ev, "recent")
	}
}

// bufferFilterEvent stores a replaceable-filter candidate under the
// per-sub and per-connection count/byte caps. Caller holds s.mu.
func (s *clientSession) bufferFilterEvent(cs *clientSub, fs *filterState, ev *eventMeta, side string) {
	size := int64(len(ev.Raw))
	if cs.buffered >= s.m.maxBufferedEvents() ||
		(s.m.maxBufferedBytesLimit() > 0 && s.bufferedBytes+size > s.m.maxBufferedBytesLimit()) {
		s.failClientSubLocked(cs, "error: query too large")
		return
	}
	cs.buffered++
	fs.buffered++
	cs.bufferedBytes += size
	fs.bufferedBytes += size
	s.bufferedBytes += size
	if side == "hist" {
		fs.histEvs = append(fs.histEvs, ev)
	} else {
		fs.recentEvs = append(fs.recentEvs, ev)
	}
}

func (s *clientSession) releaseFilterBuffer(fs *filterState) {
	if fs.buffered > 0 {
		fs.parent.buffered -= fs.buffered
		if fs.parent.buffered < 0 {
			fs.parent.buffered = 0
		}
		fs.buffered = 0
	}
	if fs.bufferedBytes > 0 {
		fs.parent.bufferedBytes -= fs.bufferedBytes
		s.bufferedBytes -= fs.bufferedBytes
		if fs.parent.bufferedBytes < 0 {
			fs.parent.bufferedBytes = 0
		}
		if s.bufferedBytes < 0 {
			s.bufferedBytes = 0
		}
		fs.bufferedBytes = 0
	}
	fs.recentEvs = nil
	fs.histEvs = nil
}

func (s *clientSession) handleUpstreamEOSE(sub *upstreamSub) {
	fs := sub.parent
	if fs.done {
		return
	}
	if sub.side == "hist" {
		s.finishFilter(fs)
		return
	}

	if fs.N == 0 {
		s.finishFilter(fs)
		return
	}
	if !fs.histPossible {
		s.finishFilter(fs)
		return
	}
	if fs.f.replaceable {
		if s.effectiveCount(fs.recentEvs) >= fs.N {
			s.m.metrics.histSkipped.Add(1)
			s.finishFilter(fs)
			return
		}
		s.startHist(fs, fs.N)
		return
	}
	rem := fs.N - fs.recentCount
	if rem <= 0 {
		s.m.metrics.histSkipped.Add(1)
		s.finishFilter(fs)
		return
	}
	s.startHist(fs, rem)
}

func (s *clientSession) startFilter(cs *clientSub, idx int, raw json.RawMessage, T int64) bool {
	if cs.failed {
		return false
	}
	if s.m.cfg.maxFilterBytes > 0 && len(raw) > s.m.cfg.maxFilterBytes {
		s.sendClosed(cs.id, "invalid: filter too large")
		return false
	}
	size := len(raw)
	if lim := s.m.maxTotalFilterBytesLimit(); lim > 0 && s.filterBytes+size > lim {
		s.sendClosed(cs.id, "error: query too large")
		return false
	}
	f, err := parseShardFilter(raw, s.m.cfg.maxFilterLimit)
	if err != nil {
		s.sendClosed(cs.id, "invalid: "+err.Error())
		return false
	}
	fs := &filterState{parent: cs, idx: idx, f: f, raw: raw, rawBytes: size, N: f.limit}
	cs.filters = append(cs.filters, fs)
	cs.filterBytes += size
	s.filterBytes += size

	recentOK := f.recentExists(T)
	histOK := s.m.cfg.histURL != "" && f.histExists(T)
	fs.histPossible = histOK
	if recentOK && histOK && f.limit != 0 {
		cs.spanning = true
	}

	if f.limit == 0 {
		if recentOK {
			s.startRecent(fs, 0)
		} else {
			fs.done = true
		}
		return true
	}
	if recentOK {
		s.startRecent(fs, f.limit)
		return true
	}
	if histOK {
		s.startHist(fs, f.limit)
		return true
	}
	fs.done = true
	return true
}

func (s *clientSession) startRecent(fs *filterState, limit int64) {
	raw, err := fs.f.recentJSON(s.m.boundary.getRead(), limit)
	if err != nil {
		s.finishFilter(fs)
		return
	}
	id := s.nextInternal("r")
	sub := &upstreamSub{id: id, side: "recent", parent: fs, count: 0}
	fs.recent = sub
	fs.parent.hasRecent = true
	s.subs[id] = sub
	if !fs.pendingCount {
		fs.parent.pending++
		fs.pendingCount = true
	}
	msg := buildREQ(id, raw)
	u, err := s.ensureRecent()
	if err != nil {
		delete(s.subs, id)
		fs.recent = nil
		s.failClientSubLocked(fs.parent, "error: recent relay unavailable")
		return
	}
	if err := u.send(msg); err != nil {
		delete(s.subs, id)
		fs.recent = nil
		s.failClientSubLocked(fs.parent, "error: recent relay unavailable")
	}
}

func (s *clientSession) startHist(fs *filterState, limit int64) {
	if fs.histSent || fs.done {
		return
	}
	fs.histSent = true
	T := s.m.boundary.getRead()
	raw, err := fs.f.histJSON(T, limit)
	if err != nil {
		s.finishFilter(fs)
		return
	}
	id := s.nextInternal("h")
	sub := &upstreamSub{id: id, side: "hist", parent: fs}
	fs.hist = sub
	s.subs[id] = sub
	if !fs.pendingCount {
		fs.parent.pending++
		fs.pendingCount = true
	}
	u, err := s.ensureHist()
	if err != nil {
		delete(s.subs, id)
		fs.hist = nil
		s.m.metrics.histDown.Add(1)
		s.finishFilter(fs)
		return
	}
	if err := u.send(buildREQ(id, raw)); err != nil {
		delete(s.subs, id)
		fs.hist = nil
		s.m.metrics.histDown.Add(1)
		s.finishFilter(fs)
	}
}

func (s *clientSession) finishFilter(fs *filterState) {
	if fs.done || fs.parent.failed {
		return
	}
	fs.done = true
	if fs.f.replaceable {
		s.emitBuffered(fs)
	}
	if fs.hist != nil {
		s.connMu.Lock()
		hu := s.hist
		s.connMu.Unlock()
		if hu != nil {
			_ = hu.send(buildCLOSE(fs.hist.id))
		}
		delete(s.subs, fs.hist.id)
		fs.hist = nil
	}
	cs := fs.parent
	if fs.pendingCount {
		cs.pending--
		fs.pendingCount = false
	}
	if cs.pending <= 0 && !cs.eoseSent {
		cs.eoseSent = true
		cs.live = cs.hasRecent
		s.sendEOSE(cs)
		cs.seenInitial = nil
	}
}

func (s *clientSession) emitBuffered(fs *filterState) {
	defer s.releaseFilterBuffer(fs)
	if fs.N <= 0 {
		return
	}
	byID := make(map[string]*eventMeta, len(fs.recentEvs)+len(fs.histEvs))
	side := make(map[string]string, len(fs.recentEvs)+len(fs.histEvs))
	for _, ev := range fs.recentEvs {
		byID[ev.ID] = ev
		side[ev.ID] = "recent"
	}
	for _, ev := range fs.histEvs {
		byID[ev.ID] = ev
		if _, ok := side[ev.ID]; !ok {
			side[ev.ID] = "hist"
		}
	}
	best := newReplaceableBest()
	var regular []*eventMeta
	for _, ev := range byID {
		if ev.replaceKey() != "" {
			best.add(ev)
		} else {
			regular = append(regular, ev)
		}
	}
	all := regular
	for _, ev := range best.byKey {
		all = append(all, ev)
	}
	sortEventsDesc(all)
	remaining := fs.N
	for _, ev := range all {
		if remaining <= 0 {
			break
		}
		remaining--
		if s.m.queue.Tombstoned(ev) {
			s.m.metrics.evSkipped.Add(1)
			continue
		}
		src := side[ev.ID]
		if src == "" {
			src = "recent"
		}
		s.forwardInitial(fs, ev, src)
	}
}

func (s *clientSession) effectiveCount(evs []*eventMeta) int64 {
	byID := make(map[string]*eventMeta, len(evs))
	for _, ev := range evs {
		byID[ev.ID] = ev
	}
	best := newReplaceableBest()
	var regular int64
	for _, ev := range byID {
		if ev.replaceKey() != "" {
			best.add(ev)
		} else {
			regular++
		}
	}
	return regular + int64(len(best.byKey))
}

func (s *clientSession) forwardInitial(fs *filterState, ev *eventMeta, side string) {
	cs := fs.parent
	if cs.seenInitial != nil {
		if _, ok := cs.seenInitial[ev.ID]; ok {
			s.m.metrics.evSkipped.Add(1)
			return
		}
		if !cs.dedupeOff && len(cs.seenInitial) >= s.m.cfg.maxSeen {
			cs.dedupeOff = true
			log.Printf("mux: initial dedupe cap reached (sub=%q)", cs.id)
		}
		if !cs.dedupeOff {
			cs.seenInitial[ev.ID] = struct{}{}
		}
	}
	if side == "hist" {
		s.m.metrics.evHist.Add(1)
	} else {
		s.m.metrics.evRecent.Add(1)
	}
	s.sendEvent(cs, ev.Raw)
}

func (s *clientSession) forwardLive(cs *clientSub, ev *eventMeta) {
	if cs.seenLive == nil {
		cs.seenLive = newIDCache(s.m.cfg.maxLiveSeen)
	}
	if !cs.seenLive.add(ev.ID) {
		s.m.metrics.evSkipped.Add(1)
		return
	}
	s.m.metrics.evRecent.Add(1)
	s.sendEvent(cs, ev.Raw)
}

func eventFrame(id string, raw json.RawMessage) []byte {
	idJSON, err := json.Marshal(id)
	if err != nil {
		return nil
	}
	b := make([]byte, 0, len(raw)+len(idJSON)+16)
	b = append(b, `["EVENT",`...)
	b = append(b, idJSON...)
	b = append(b, ',')
	b = append(b, raw...)
	b = append(b, ']')
	return b
}

func (s *clientSession) sendEvent(cs *clientSub, raw json.RawMessage) {
	if b := eventFrame(cs.id, raw); b != nil {
		s.sendClient(b)
	}
}

func (s *clientSession) sendEOSE(cs *clientSub) {
	s.sendClientJSON([]any{"EOSE", cs.id})
}

func (s *clientSession) sendClosed(id, reason string) {
	s.sendClientJSON([]any{"CLOSED", id, reason})
}

func buildREQ(id string, filter json.RawMessage) []byte {
	b := make([]byte, 0, len(filter)+len(id)+16)
	b = append(b, `["REQ","`...)
	b = append(b, id...)
	b = append(b, `",`...)
	b = append(b, filter...)
	b = append(b, ']')
	return b
}

func buildREQMany(id string, filters []json.RawMessage) []byte {
	b := make([]byte, 0, len(id)+32)
	b = append(b, `["REQ","`...)
	b = append(b, id...)
	b = append(b, '"')
	for _, f := range filters {
		b = append(b, ',')
		b = append(b, f...)
	}
	b = append(b, ']')
	return b
}

func buildCLOSE(id string) []byte {
	b := make([]byte, 0, len(id)+16)
	b = append(b, `["CLOSE","`...)
	b = append(b, id...)
	b = append(b, `"]`...)
	return b
}

func buildCOUNTMany(id string, filters []json.RawMessage) []byte {
	b := make([]byte, 0, len(id)+32)
	b = append(b, `["COUNT","`...)
	b = append(b, id...)
	b = append(b, '"')
	for _, f := range filters {
		b = append(b, ',')
		b = append(b, f...)
	}
	b = append(b, ']')
	return b
}

func rawString(v json.RawMessage) (string, error) {
	var s string
	err := json.Unmarshal(v, &s)
	return s, err
}

func (s *clientSession) handleClient(data []byte) {
	var arr []json.RawMessage
	if err := json.Unmarshal(data, &arr); err != nil || len(arr) == 0 {
		s.forwardRecent(data)
		return
	}
	cmd, _ := rawString(arr[0])
	switch cmd {
	case "REQ":
		s.handleClientREQ(arr, data)
	case "CLOSE":
		s.handleClientCLOSE(arr, data)
	case "EVENT":
		s.handleClientEVENT(arr, data)
	case "COUNT":
		s.handleClientCOUNT(arr, data)
	default:
		s.forwardRecent(data)
	}
}

func (s *clientSession) forwardRecent(data []byte) {
	u, err := s.ensureRecent()
	if err != nil {
		return
	}
	_ = u.send(data)
}

func (s *clientSession) handleClientREQ(arr []json.RawMessage, original []byte) {
	if len(arr) < 3 {
		s.forwardRecent(original)
		return
	}
	id, err := rawString(arr[1])
	if err != nil || id == "" || len(id) > 64 {
		s.forwardRecent(original)
		return
	}
	if len(arr)-2 > s.m.cfg.maxFilters {
		s.sendClosed(id, "invalid: too many filters")
		return
	}
	s.m.metrics.reqTotal.Add(1)
	T, _ := s.m.boundary.get()

	s.mu.Lock()
	if old := s.clientSubs[id]; old != nil {
		s.closeClientSubLocked(old)
	} else if s.m.cfg.maxFilters > 0 && len(s.clientSubs) >= s.m.cfg.maxFilters {
		s.mu.Unlock()
		s.sendClosed(id, "error: too many subscriptions")
		return
	}
	cs := &clientSub{id: id, seenInitial: make(map[string]struct{})}
	s.clientSubs[id] = cs
	ok := true
	for i := 2; i < len(arr); i++ {
		if !s.startFilter(cs, i-2, arr[i], T) {
			ok = false
			break
		}
	}
	if !ok {
		s.closeClientSubLocked(cs)
		delete(s.clientSubs, id)
		s.mu.Unlock()
		return
	}
	if cs.failed {
		s.mu.Unlock()
		return
	}
	if cs.spanning {
		s.m.metrics.reqSplit.Add(1)
	}
	if cs.pending == 0 && !cs.eoseSent {
		cs.eoseSent = true
		cs.live = cs.hasRecent
		s.sendEOSE(cs)
		cs.seenInitial = nil
	}
	s.mu.Unlock()
}

func (s *clientSession) handleClientCLOSE(arr []json.RawMessage, original []byte) {
	if len(arr) < 2 {
		s.forwardRecent(original)
		return
	}
	id, err := rawString(arr[1])
	if err != nil {
		s.forwardRecent(original)
		return
	}
	s.mu.Lock()
	cs := s.clientSubs[id]
	if cs != nil {
		s.closeClientSubLocked(cs)
		delete(s.clientSubs, id)
	}
	var ct *countState
	for _, c := range s.counts {
		if c.clientID == id {
			ct = c
			break
		}
	}
	if ct != nil {
		if ct.recentID != "" {
			if ru := s.getRecentConn(); ru != nil {
				_ = ru.send(buildCLOSE(ct.recentID))
			}
		}
		if ct.histID != "" {
			if hu := s.getHistConn(); hu != nil {
				_ = hu.send(buildCLOSE(ct.histID))
			}
		}
		delete(s.counts, ct.recentID)
		delete(s.counts, ct.histID)
	}
	s.mu.Unlock()
	if cs == nil && ct == nil {
		s.forwardRecent(original)
	}
}

func (s *clientSession) failClientSubLocked(cs *clientSub, reason string) {
	if cs.failed {
		return
	}
	cs.failed = true
	s.sendClosed(cs.id, reason)
	s.closeClientSubLocked(cs)
	delete(s.clientSubs, cs.id)
}

func (s *clientSession) closeClientSubLocked(cs *clientSub) {
	if cs.closed {
		return
	}
	cs.closed = true
	if cs.filterBytes > 0 {
		s.filterBytes -= cs.filterBytes
		if s.filterBytes < 0 {
			s.filterBytes = 0
		}
		cs.filterBytes = 0
	}
	ru := s.getRecentConn()
	hu := s.getHistConn()
	for _, fs := range cs.filters {
		s.releaseFilterBuffer(fs)
		if fs.recent != nil {
			if ru != nil {
				_ = ru.send(buildCLOSE(fs.recent.id))
			}
			delete(s.subs, fs.recent.id)
			fs.recent = nil
		}
		if fs.hist != nil {
			if hu != nil {
				_ = hu.send(buildCLOSE(fs.hist.id))
			}
			delete(s.subs, fs.hist.id)
			fs.hist = nil
		}
	}
}

func (s *clientSession) handleClientEVENT(arr []json.RawMessage, original []byte) {
	if len(arr) < 2 {
		s.forwardRecent(original)
		return
	}
	ev, err := parseEvent(arr[1])
	if err != nil || ev.ID == "" || ev.CreatedAt <= 0 {
		s.forwardRecent(original)
		return
	}
	_, Twrite := s.m.boundary.get()

	if ev.Kind == 5 {
		ids, addrs := deletionFromEvent(ev)
		// Always let the recent relay validate the signature and apply its
		// own deletion logic. The old-event shortcut here used to queue
		// attacker-controlled targets without any signature check; never
		// queue anything until the trusted recent shard returns OK.
		if len(ids) == 0 && len(addrs) == 0 {
			s.forwardRecent(original)
			return
		}
		s.mu.Lock()
		if len(s.pendingWrit) >= maxPendingWrites {
			s.mu.Unlock()
			s.sendOK(ev.ID, false, "error: too many pending deletions")
			return
		}
		s.pendingWrit[ev.ID] = &pendingWrite{author: ev.Pubkey, ids: ids, addrs: addrs, raw: append(json.RawMessage(nil), original...), at: time.Now()}
		s.mu.Unlock()
		s.forwardRecent(original)
		return
	}

	if Twrite > 0 && ev.CreatedAt < Twrite {
		s.m.metrics.oldRejected.Add(1)
		s.sendOK(ev.ID, false, "invalid: event is older than this relay's live window")
		return
	}
	s.forwardRecent(original)
}

func (s *clientSession) sendOK(id string, ok bool, msg string) {
	s.sendClientJSON([]any{"OK", id, ok, msg})
}

func (s *clientSession) bestEffortHist(raw []byte) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("mux: best-effort hist panic: %v", r)
		}
	}()
	u, err := s.ensureHist()
	if err != nil {
		return
	}
	var arr []json.RawMessage
	if json.Unmarshal(raw, &arr) != nil || len(arr) < 2 {
		return
	}
	var out []byte
	if len(arr) >= 2 {
		out = make([]byte, 0, len(raw)+10)
		out = append(out, `["EVENT",`...)
		out = append(out, arr[1]...)
		out = append(out, ']')
	}
	if len(out) == 0 {
		return
	}
	_ = u.send(out)
}

func (s *clientSession) handleUpstreamOK(side string, arr []json.RawMessage) {
	if len(arr) < 3 {
		if side == "recent" {
			s.sendClientJSON(arr)
		}
		return
	}
	id, _ := rawString(arr[1])
	var ok bool
	_ = json.Unmarshal(arr[2], &ok)
	raw, _ := json.Marshal(arr)

	if side == "hist" {
		// Hist OKs are usually for our best-effort kind-5 push. The client
		// already has the authoritative recent OK, or a synthetic one.
		return
	}
	s.mu.Lock()
	pw := s.pendingWrit[id]
	var queueErr error
	if pw != nil && ok && s.m.cfg.histURL != "" {
		if queueErr = s.m.queue.Append(pw.author, pw.ids, pw.addrs); queueErr == nil {
			s.m.metrics.k5Queued.Add(1)
		} else {
			logQueueError("append", queueErr)
		}
	}
	if pw != nil {
		delete(s.pendingWrit, id)
	}
	s.mu.Unlock()
	if pw != nil && ok && s.m.cfg.histURL != "" {
		go s.bestEffortHist(pw.raw)
	}
	if queueErr != nil {
		s.sendOK(id, false, "error: deletion queue unavailable, retry later")
		return
	}
	s.sendClient(raw)
}

func (s *clientSession) handleUpstreamClosed(side string, arr []json.RawMessage) {
	id, _ := rawString(arr[1])
	s.mu.Lock()
	if side == "hist" {
		if sub := s.subs[id]; sub != nil {
			s.m.metrics.histDown.Add(1)
			s.finishFilter(sub.parent)
			s.mu.Unlock()
			return
		}
		if cs := s.counts[id]; cs != nil {
			cs.pending--
			delete(s.counts, id)
			if cs.pending <= 0 {
				s.finishCountLocked(cs)
			}
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
		return
	}

	sub := s.subs[id]
	if sub != nil {
		reason := "error: recent relay closed subscription"
		if len(arr) >= 3 {
			if r, err := rawString(arr[2]); err == nil && r != "" {
				reason = r
			}
		}
		// The whole client subscription is unusable once one of its filters
		// was closed upstream. Clean every internal sub so rejected REQs
		// cannot leak state (strfry closes subscriptions at its caps).
		s.failClientSubLocked(sub.parent.parent, reason)
		s.mu.Unlock()
		return
	}
	if cs := s.counts[id]; cs != nil {
		cs.pending--
		delete(s.counts, id)
		if cs.pending <= 0 {
			s.finishCountLocked(cs)
		}
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
}

func (s *clientSession) handleClientCOUNT(arr []json.RawMessage, original []byte) {
	if len(arr) < 3 {
		s.forwardRecent(original)
		return
	}
	id, err := rawString(arr[1])
	if err != nil || id == "" || len(id) > 64 {
		s.forwardRecent(original)
		return
	}
	if len(arr)-2 > s.m.cfg.maxFilters {
		s.sendClosed(id, "invalid: too many filters")
		return
	}
	s.m.metrics.countTotal.Add(1)
	T, _ := s.m.boundary.get()

	var recentFilters []json.RawMessage
	var histFilters []json.RawMessage
	parsed := 0
	for i := 2; i < len(arr); i++ {
		if s.m.cfg.maxFilterBytes > 0 && len(arr[i]) > s.m.cfg.maxFilterBytes {
			s.sendClosed(id, "invalid: filter too large")
			return
		}
		f, err := parseShardFilter(arr[i], s.m.cfg.maxFilterLimit)
		if err != nil {
			s.forwardRecent(original)
			return
		}
		parsed++
		if f.recentExists(T) {
			since := T
			if f.hasSince && f.since > since {
				since = f.since
			}
			raw, err := rewriteFilter(f.raw, &since, nil, nil)
			if err == nil {
				recentFilters = append(recentFilters, raw)
			}
		}
		if s.m.cfg.histURL != "" && f.histExists(T) {
			u := T - 1
			if f.hasUntil && f.until < u {
				u = f.until
			}
			raw, err := rewriteFilter(f.raw, nil, &u, nil)
			if err == nil {
				histFilters = append(histFilters, raw)
			}
		}
	}
	if parsed == 0 {
		s.forwardRecent(original)
		return
	}
	cs := &countState{clientID: id, approx: len(recentFilters) > 0 && len(histFilters) > 0}
	if len(recentFilters) > 0 {
		cs.recentID = s.nextInternal("c")
		cs.pending++
	}
	if len(histFilters) > 0 {
		cs.histID = s.nextInternal("c")
		cs.pending++
	}
	if cs.pending == 0 {
		s.sendClientJSON([]any{"COUNT", id, map[string]any{"count": 0}})
		return
	}
	s.mu.Lock()
	if len(s.counts) >= 2*s.m.maxCountStatesLimit() {
		s.mu.Unlock()
		s.sendClosed(id, "error: too many pending count requests")
		return
	}
	if cs.recentID != "" {
		s.counts[cs.recentID] = cs
	}
	if cs.histID != "" {
		s.counts[cs.histID] = cs
	}
	s.mu.Unlock()
	failCountSide := func(internalID string) {
		s.mu.Lock()
		delete(s.counts, internalID)
		cs.pending--
		if cs.pending <= 0 {
			s.finishCountLocked(cs)
		}
		s.mu.Unlock()
	}
	if cs.recentID != "" {
		u, err := s.ensureRecent()
		if err != nil {
			failCountSide(cs.recentID)
		} else if err := u.send(buildCOUNTMany(cs.recentID, recentFilters)); err != nil {
			failCountSide(cs.recentID)
		}
	}
	if cs.histID != "" {
		u, err := s.ensureHist()
		if err != nil {
			s.m.metrics.histDown.Add(1)
			failCountSide(cs.histID)
		} else if err := u.send(buildCOUNTMany(cs.histID, histFilters)); err != nil {
			failCountSide(cs.histID)
		}
	}
	s.mu.Lock()
	if cs.pending <= 0 {
		s.finishCountLocked(cs)
	}
	s.mu.Unlock()
}

func (s *clientSession) handleUpstreamCount(internalID string, arr []json.RawMessage) {
	if len(arr) < 3 {
		return
	}
	var body struct {
		Count       int64 `json:"count"`
		Approximate bool  `json:"approximate"`
		Limited     bool  `json:"limited"`
	}
	if json.Unmarshal(arr[2], &body) != nil {
		return
	}
	s.mu.Lock()
	cs := s.counts[internalID]
	if cs == nil {
		s.mu.Unlock()
		return
	}
	cs.sum += body.Count
	cs.approx = cs.approx || body.Approximate
	cs.limited = cs.limited || body.Limited
	cs.pending--
	delete(s.counts, internalID)
	if cs.pending <= 0 {
		s.finishCountLocked(cs)
	}
	s.mu.Unlock()
}

// finishCountLocked assumes s.mu is held.
func (s *clientSession) finishCountLocked(cs *countState) {
	if cs.done {
		return
	}
	cs.done = true
	body := map[string]any{"count": cs.sum}
	if cs.approx {
		body["approximate"] = true
	}
	if cs.limited {
		body["limited"] = true
	}
	s.sendClientJSON([]any{"COUNT", cs.clientID, body})
}
