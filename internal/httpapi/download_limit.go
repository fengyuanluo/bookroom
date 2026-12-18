package httpapi

import (
	"net/http"
	"sync"

	"bookroom/internal/apperr"
)

const (
	defaultDownloadGlobalConcurrency  = 64
	defaultDownloadPerUserConcurrency = 8
	maxDownloadGlobalConcurrency      = 512
	maxDownloadPerUserConcurrency     = 64
)

type downloadLimiter struct {
	mu        sync.Mutex
	globalCap int
	perUser   int
	used      int
	byUser    map[string]int
}

func newDownloadLimiter(globalCap, perUser int) *downloadLimiter {
	if globalCap <= 0 {
		globalCap = defaultDownloadGlobalConcurrency
	}
	if perUser <= 0 {
		perUser = defaultDownloadPerUserConcurrency
	}
	if perUser > globalCap {
		perUser = globalCap
	}
	return &downloadLimiter{
		globalCap: globalCap,
		perUser:   perUser,
		byUser:    map[string]int{},
	}
}

var sharedDownloadLimiter = newDownloadLimiter(
	longTaskLimitFromEnv("BOOKROOM_DOWNLOAD_GLOBAL_CONCURRENCY", defaultDownloadGlobalConcurrency, maxDownloadGlobalConcurrency),
	longTaskLimitFromEnv("BOOKROOM_DOWNLOAD_PER_USER_CONCURRENCY", defaultDownloadPerUserConcurrency, maxDownloadPerUserConcurrency),
)

func errDownloadBusy() error {
	ae := apperr.New(http.StatusTooManyRequests, "too-many-downloads",
		"too many concurrent downloads in progress; retry shortly")
	ae.Header = http.Header{"Retry-After": {"5"}}
	return ae
}

func (l *downloadLimiter) acquire(userID string) (func(), error) {
	if userID == "" {
		userID = "_anonymous"
	}
	l.mu.Lock()
	if l.used >= l.globalCap || l.byUser[userID] >= l.perUser {
		l.mu.Unlock()
		return nil, errDownloadBusy()
	}
	l.used++
	l.byUser[userID]++
	l.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			l.used--
			if l.byUser[userID] <= 1 {
				delete(l.byUser, userID)
			} else {
				l.byUser[userID]--
			}
			l.mu.Unlock()
		})
	}, nil
}

func (s *Server) acquireDownloadSlot(userID string) (func(), error) {
	if s != nil && s.dlLimiter != nil {
		return s.dlLimiter.acquire(userID)
	}
	return sharedDownloadLimiter.acquire(userID)
}
