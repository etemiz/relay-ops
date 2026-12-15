package main

// Weekly per-IP quota: a rolling 7-day sum of weighted event units for
// low-WoT senders, used to escalate sustained sub-daily grinders to a
// flood-ban.sh ufw ban.
//
// Design notes:
//   - Only a low-WoT IP that crosses a daily floor is tracked, so the map
//     stays proportional to meaningful senders, not every IP the relay
//     sees (lol can hold >800k event-sending IPs in one window).
//   - Each tracked IP keeps 7 daily buckets indexed by UTC day%7. On a
//     day advance the intervening slots are zeroed, giving an exact
//     rolling 7-day sum.
//   - Promotion seeds today's bucket with the IP's current daily spend
//     (ipday cur bucket, which already includes this event). Events from
//     days before promotion are lost, bounded by 7*floor (~3500 units).
//   - Persistence is write-behind into the shared counters env (sub-db
//     "ipweek"), flushed by the maintenance tick and on shutdown.
//   - Expired entries are removed from RAM and disk by Prune().

import (
	"encoding/binary"
	"sync"
	"time"

	"github.com/etemiz/relay-ops/internal/lmdb"
)

const (
	weekBuckets     = 7
	weekTrackFloor  = 500    // daily weighted units before an IP is tracked
	weekTrackerCap  = 200000 // max tracked IPs (bounded RAM/disk)
	weekPruneEvery  = 60 * time.Second
	weekValueLen    = weekBuckets*8 + 8 // buckets + lastDay
	weekSecondsDay  = 86400
	weekLogInterval = 86400 // one weekly_quota_ip line per IP per 24h
)

type weekSeries struct {
	buckets [weekBuckets]int64
	lastDay int64
}

type weeklyQuota struct {
	mu        sync.Mutex
	db        *lmdb.DB
	days      map[string]*weekSeries
	dirty     map[string]struct{}
	deleted   map[string]struct{}
	floor     int64
	cap       int
	lastPrune time.Time
}

func dayNumber(now time.Time) int64 { return now.Unix() / weekSecondsDay }

func openWeekly(env *lmdb.Env, floor int64, cap int, now time.Time) (*weeklyQuota, error) {
	db, err := env.OpenDB("ipweek")
	if err != nil {
		return nil, err
	}
	q := &weeklyQuota{
		db:        db,
		days:      make(map[string]*weekSeries),
		dirty:     make(map[string]struct{}),
		deleted:   make(map[string]struct{}),
		floor:     floor,
		cap:       cap,
		lastPrune: now,
	}
	today := dayNumber(now)
	var expired [][]byte
	err = db.Iter(nil, func(k, v []byte) bool {
		if len(v) != weekValueLen {
			expired = append(expired, append([]byte(nil), k...))
			return true
		}
		s := &weekSeries{}
		for i := 0; i < weekBuckets; i++ {
			s.buckets[i] = int64(binary.LittleEndian.Uint64(v[i*8:]))
		}
		s.lastDay = int64(binary.LittleEndian.Uint64(v[weekBuckets*8:]))
		if s.lastDay < today-weekBuckets+1 {
			expired = append(expired, append([]byte(nil), k...))
			return true
		}
		q.days[string(append([]byte(nil), k...))] = s
		return true
	})
	if err != nil {
		return nil, err
	}
	if len(expired) > 0 {
		ops := make([]lmdb.Op, 0, len(expired))
		for _, k := range expired {
			ops = append(ops, lmdb.Op{Key: k})
		}
		if err := db.Batch(ops); err != nil {
			stderrAlert("week-boot-expire", err.Error())
		}
	}
	return q, nil
}

// advance zeroes the buckets between lastDay and today so the ring holds
// only the current 7-day window.
func (s *weekSeries) advance(today int64) {
	gap := today - s.lastDay
	if gap <= 0 {
		return
	}
	if gap >= weekBuckets {
		for i := range s.buckets {
			s.buckets[i] = 0
		}
		return
	}
	for d := s.lastDay + 1; d <= today; d++ {
		s.buckets[d%weekBuckets] = 0
	}
}

func (s *weekSeries) sum() int64 {
	var n int64
	for _, v := range s.buckets {
		n += v
	}
	return n
}

// Inc adds add units to key and returns the rolling 7-day sum. tracked is
// false when the IP is below the promotion floor (nothing stored).
// todaySpent is the IP's current daily-bucket value including add; it is
// used to seed a newly promoted entry.
func (q *weeklyQuota) Inc(key string, add int64, todaySpent int64, now time.Time) (sum int64, tracked bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	today := dayNumber(now)
	s := q.days[key]
	if s == nil {
		if todaySpent < q.floor {
			return 0, false
		}
		if len(q.days) >= q.cap {
			return 0, false
		}
		// Seed with the current daily bucket; it already includes add.
		s = &weekSeries{lastDay: today}
		s.buckets[today%weekBuckets] = todaySpent
		q.days[key] = s
		q.dirty[key] = struct{}{}
		return todaySpent, true
	}
	if today > s.lastDay {
		s.advance(today)
		s.lastDay = today
	}
	s.buckets[today%weekBuckets] += add
	q.dirty[key] = struct{}{}
	return s.sum(), true
}

// Prune drops entries with no activity inside the rolling window, from
// both RAM and (via the next Flush) disk.
func (q *weeklyQuota) Prune(now time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	today := dayNumber(now)
	for k, s := range q.days {
		if s.lastDay < today-weekBuckets+1 {
			delete(q.days, k)
			delete(q.dirty, k)
			q.deleted[k] = struct{}{}
		}
	}
}

// Flush writes changed and deleted entries in one batch (write-behind).
func (q *weeklyQuota) Flush() {
	q.mu.Lock()
	if len(q.dirty) == 0 && len(q.deleted) == 0 {
		q.mu.Unlock()
		return
	}
	ops := make([]lmdb.Op, 0, len(q.dirty)+len(q.deleted))
	for k := range q.deleted {
		ops = append(ops, lmdb.Op{Key: []byte(k)})
	}
	for k := range q.dirty {
		s := q.days[k]
		if s == nil {
			continue
		}
		ops = append(ops, lmdb.Op{Key: []byte(k), Val: encodeWeek(s)})
	}
	q.dirty = make(map[string]struct{})
	q.deleted = make(map[string]struct{})
	q.mu.Unlock()

	if err := q.db.Batch(ops); err != nil {
		stderrAlert("week-flush", err.Error())
	}
}

func encodeWeek(s *weekSeries) []byte {
	b := make([]byte, weekValueLen)
	for i := 0; i < weekBuckets; i++ {
		binary.LittleEndian.PutUint64(b[i*8:], uint64(s.buckets[i]))
	}
	binary.LittleEndian.PutUint64(b[weekBuckets*8:], uint64(s.lastDay))
	return b
}

// Tracked reports how many IPs are currently in the weekly tracker.
func (q *weeklyQuota) Tracked() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.days)
}
