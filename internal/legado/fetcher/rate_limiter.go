package fetcher

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxRateRecords      = 1024
	maxSlidingWindowCap = 1024
	minIdleEvict        = 10 * time.Minute
)

type sourceRateLimiter struct {
	mu      sync.Mutex
	records map[string]rateRecord
	order   []string
}

type rateRecord struct {
	limit       int
	interval    time.Duration
	lastUpdated time.Time
	timestamps  []time.Time
	tat         time.Time // GCRA fallback when limit > maxSlidingWindowCap
}

func newSourceRateLimiter() *sourceRateLimiter {
	return &sourceRateLimiter{records: make(map[string]rateRecord)}
}

func (l *sourceRateLimiter) wait(ctx context.Context, key string, spec string) error {
	limit, interval, ok := parseConcurrentRate(spec)
	if !ok || strings.TrimSpace(key) == "" {
		return nil
	}
	for {
		now := time.Now()
		l.mu.Lock()
		l.evictLocked(now)
		record, exists := l.records[key]
		if !exists || record.limit != limit || record.interval != interval {
			if !exists {
				l.order = append(l.order, key)
			}
			record = rateRecord{
				limit:       limit,
				interval:    interval,
				lastUpdated: now,
			}
		}

		var waitDur time.Duration
		granted := false
		if limit <= maxSlidingWindowCap {
			cutoff := now.Add(-interval)
			drop := 0
			for drop < len(record.timestamps) && !record.timestamps[drop].After(cutoff) {
				drop++
			}
			if drop > 0 {
				copy(record.timestamps, record.timestamps[drop:])
				record.timestamps = record.timestamps[:len(record.timestamps)-drop]
			}
			if len(record.timestamps) < limit {
				record.timestamps = append(record.timestamps, now)
				granted = true
			} else {
				waitDur = record.timestamps[0].Add(interval).Sub(now)
			}
		} else {
			step := max(time.Nanosecond, interval/time.Duration(limit))
			if record.tat.Before(now) {
				record.tat = now
			}
			newTAT := record.tat.Add(step)
			if newTAT.Sub(now) <= interval {
				record.tat = newTAT
				granted = true
			} else {
				waitDur = newTAT.Sub(now) - interval
			}
		}

		record.lastUpdated = now
		l.records[key] = record
		for len(l.order) > maxRateRecords {
			oldest := l.order[0]
			l.order = l.order[1:]
			delete(l.records, oldest)
		}
		l.mu.Unlock()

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

func (l *sourceRateLimiter) evictLocked(now time.Time) {
	kept := l.order[:0]
	for _, key := range l.order {
		record, ok := l.records[key]
		if !ok {
			continue
		}
		idle := record.interval
		if idle < minIdleEvict {
			idle = minIdleEvict
		}
		if now.After(record.lastUpdated.Add(record.interval).Add(idle)) {
			delete(l.records, key)
			continue
		}
		kept = append(kept, key)
	}
	l.order = kept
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
	return limit, time.Duration(intervalMS) * time.Millisecond, true
}
