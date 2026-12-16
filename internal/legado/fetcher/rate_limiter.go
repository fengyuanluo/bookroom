package fetcher

import (
	"container/list"
	"context"
	"hash/fnv"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxRateRecords      = 1024
	rateLimiterShards   = 16
	maxSlidingWindowCap = 1024
)

type sourceRateLimiter struct {
	shards [rateLimiterShards]*rateLimiterShard
}

type rateLimiterShard struct {
	mu         sync.Mutex
	maxRecords int
	records    map[string]*rateRecord
	order      *list.List
}

type rateRecord struct {
	key         string
	elem        *list.Element
	limit       int
	interval    time.Duration
	lastUpdated time.Time
	timestamps  []time.Time
	tat         time.Time // GCRA fallback when limit > maxSlidingWindowCap
	active      int       // waiters currently tracking this source; never evicted
}

func newSourceRateLimiter() *sourceRateLimiter {
	l := &sourceRateLimiter{}
	perShard := max(64, maxRateRecords/rateLimiterShards)
	for i := range l.shards {
		l.shards[i] = &rateLimiterShard{
			maxRecords: perShard,
			records:    make(map[string]*rateRecord),
			order:      list.New(),
		}
	}
	return l
}

func (l *sourceRateLimiter) shardFor(key string) *rateLimiterShard {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return l.shards[int(h.Sum32())&(rateLimiterShards-1)]
}

func (l *sourceRateLimiter) wait(ctx context.Context, key string, spec string) error {
	limit, interval, ok := parseConcurrentRate(spec)
	if !ok || strings.TrimSpace(key) == "" {
		return nil
	}
	sh := l.shardFor(key)
	now := time.Now()
	sh.mu.Lock()
	rec, exists := sh.records[key]
	if !exists {
		rec = &rateRecord{
			key:         key,
			limit:       limit,
			interval:    interval,
			lastUpdated: now,
		}
		rec.elem = sh.order.PushBack(rec)
		sh.records[key] = rec
		sh.evictLocked()
	} else {
		if rec.limit != limit || rec.interval != interval {
			// F-42: spec change must NOT clear the window. JS
			// putConcurrent alternating specs previously reset its own
			// rate limit at will. Timestamps/TAT carry over; the new
			// limit/interval applies to the retained history.
			rec.limit = limit
			rec.interval = interval
		}
		rec.lastUpdated = now
		if rec.elem != nil {
			sh.order.MoveToBack(rec.elem)
		}
	}
	rec.active++
	sh.mu.Unlock()

	defer func() {
		sh.mu.Lock()
		rec.active--
		rec.lastUpdated = time.Now()
		if cur, still := sh.records[key]; still && cur == rec && rec.elem != nil {
			sh.order.MoveToBack(rec.elem)
		}
		sh.mu.Unlock()
	}()

	for {
		now := time.Now()
		sh.mu.Lock()
		rec.lastUpdated = now
		if rec.elem != nil {
			sh.order.MoveToBack(rec.elem)
		}
		var waitDur time.Duration
		granted := false
		if rec.limit <= maxSlidingWindowCap {
			cutoff := now.Add(-rec.interval)
			drop := 0
			for drop < len(rec.timestamps) && !rec.timestamps[drop].After(cutoff) {
				drop++
			}
			if drop > 0 {
				copy(rec.timestamps, rec.timestamps[drop:])
				rec.timestamps = rec.timestamps[:len(rec.timestamps)-drop]
			}
			if len(rec.timestamps) < rec.limit {
				rec.timestamps = append(rec.timestamps, now)
				granted = true
			} else {
				waitDur = rec.timestamps[0].Add(rec.interval).Sub(now)
			}
		} else {
			step := max(time.Nanosecond, rec.interval/time.Duration(rec.limit))
			if rec.tat.Before(now) {
				rec.tat = now
			}
			newTAT := rec.tat.Add(step)
			if newTAT.Sub(now) <= rec.interval {
				rec.tat = newTAT
				granted = true
			} else {
				waitDur = newTAT.Sub(now) - rec.interval
			}
		}
		sh.mu.Unlock()

		if granted {
			return nil
		}
		if waitDur <= 0 {
			waitDur = time.Millisecond
		}
		timer := time.NewTimer(waitDur)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// evictLocked removes least-recently-used inactive records. Active records
// (waiters currently tracking this source) are never evicted.
func (sh *rateLimiterShard) evictLocked() {
	for len(sh.records) > sh.maxRecords {
		var victim *rateRecord
		for elem := sh.order.Front(); elem != nil; elem = elem.Next() {
			rec := elem.Value.(*rateRecord)
			if rec.active == 0 {
				victim = rec
				break
			}
		}
		if victim == nil {
			return
		}
		sh.order.Remove(victim.elem)
		victim.elem = nil
		delete(sh.records, victim.key)
	}
}

func parseConcurrentRate(spec string) (int, time.Duration, bool) {
	spec = strings.TrimSpace(spec)
	if spec == "" || spec == "0" {
		return 0, 0, false
	}
	limit := 1
	intervalText := spec
	if before, after, ok := strings.Cut(spec, "/"); ok {
		parsed, err := strconv.Atoi(strings.TrimSpace(before))
		if err != nil {
			return 0, 0, false
		}
		limit = parsed
		intervalText = after
	}
	intervalMS, err := strconv.Atoi(strings.TrimSpace(intervalText))
	if err != nil || limit <= 0 || intervalMS <= 0 {
		return 0, 0, false
	}
	if limit > 10000 {
		limit = 10000
	}
	if intervalMS > 3600000 {
		intervalMS = 3600000
	}
	return limit, time.Duration(intervalMS) * time.Millisecond, true
}
