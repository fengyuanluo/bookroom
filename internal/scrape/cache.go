package scrape

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"bookroom/internal/model"
)

// Service-wide bounds (F-13/F-37): a global provider-call semaphore caps
// total concurrent upstream calls across every Search/autoFill/Apply/Test,
// and short-TTL singleflight caches stop identical queries from re-hitting
// every provider. Caches are byte-bounded, negative entries are short and
// never store context errors, and the leader runs on a detached context so
// one caller's cancellation cannot poison followers (F-41).
const (
	providerCallConcurrency = 16
	searchCacheTTL          = 60 * time.Second
	getCacheTTL             = 60 * time.Second
	coverCacheTTL           = time.Hour
	maxCacheEntries         = 512
	maxSearchCacheBytes     = 8 << 20
	maxCoverCacheBytes      = 32 << 20
	maxCoverCacheEntries    = 128
	coverFetchTimeout       = 10 * time.Second
	maxCoverBytes           = 10 << 20
	// Candidate bounds applied before scoring (F-37).
	maxRawCandidates   = 50
	maxCandidateTitle  = 512
	maxCandidateAuthor = 256
	maxCandidateDesc   = 4000
	maxCandidateField  = 512
	maxCandidateURL    = 2048
	maxCandidateTag    = 128
)

type searchCacheEntry struct {
	cands   []Candidate
	err     error
	expires time.Time
	size    int
}

type searchCall struct {
	done  chan struct{}
	cands []Candidate
	err   error
}

type getCacheEntry struct {
	cand    Candidate
	expires time.Time
	size    int
}

type getCall struct {
	done chan struct{}
	cand Candidate
	err  error
}

type coverCacheEntry struct {
	data    []byte
	ext     string
	expires time.Time
}

type coverCall struct {
	done chan struct{}
	data []byte
	ext  string
}

func (s *Service) providerSem() chan struct{} {
	s.runtimeMu.Lock()
	defer s.runtimeMu.Unlock()
	if s.sem == nil {
		s.sem = make(chan struct{}, providerCallConcurrency)
	}
	return s.sem
}

// acquireProviderCall takes a global provider-call slot, respecting ctx.
func (s *Service) acquireProviderCall(ctx context.Context) (func(), error) {
	sem := s.providerSem()
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Service) providerGeneration(id string) uint64 {
	s.runtimeMu.Lock()
	defer s.runtimeMu.Unlock()
	return s.generations[id]
}

// bumpGeneration invalidates cached results for a provider after a config
// change, rebuild or pause reset.
func (s *Service) bumpGeneration(id string) {
	s.runtimeMu.Lock()
	if s.generations == nil {
		s.generations = map[string]uint64{}
	}
	s.generations[id]++
	s.runtimeMu.Unlock()
}

func truncateRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max])
}

// sanitizeCandidates caps count and field sizes before scoring or applying,
// so an oversized upstream payload cannot blow up similarity computation or
// stored metadata (F-37).
func sanitizeCandidates(in []Candidate) []Candidate {
	if len(in) > maxRawCandidates {
		in = in[:maxRawCandidates]
	}
	out := make([]Candidate, len(in))
	for i, c := range in {
		out[i] = sanitizeCandidate(c)
	}
	return out
}

func cloneWebnovelInfo(w *model.WebnovelInfo) *model.WebnovelInfo {
	if w == nil {
		return nil
	}
	cp := &model.WebnovelInfo{}
	if w.ChapterCount != nil {
		v := *w.ChapterCount
		cp.ChapterCount = &v
	}
	if w.LatestChapter != nil {
		v := *w.LatestChapter
		cp.LatestChapter = &v
	}
	if w.LatestUpdate != nil {
		v := *w.LatestUpdate
		cp.LatestUpdate = &v
	}
	if w.SourceUrl != nil {
		v := *w.SourceUrl
		cp.SourceUrl = &v
	}
	if w.Status != nil {
		v := *w.Status
		cp.Status = &v
	}
	if w.WordCount != nil {
		v := *w.WordCount
		cp.WordCount = &v
	}
	return cp
}

func sanitizeWebnovelInfo(w *model.WebnovelInfo) *model.WebnovelInfo {
	if w == nil {
		return nil
	}
	cp := cloneWebnovelInfo(w)
	if cp.LatestChapter != nil {
		v := truncateRunes(*cp.LatestChapter, maxCandidateField)
		cp.LatestChapter = &v
	}
	if cp.LatestUpdate != nil {
		v := truncateRunes(*cp.LatestUpdate, 64)
		cp.LatestUpdate = &v
	}
	if cp.SourceUrl != nil {
		v := truncateRunes(*cp.SourceUrl, maxCandidateURL)
		cp.SourceUrl = &v
	}
	if cp.Status != nil {
		v := model.WebnovelInfoStatus(truncateRunes(string(*cp.Status), 32))
		cp.Status = &v
	}
	return cp
}

func sanitizeCandidate(c Candidate) Candidate {
	c.Title = truncateRunes(c.Title, maxCandidateTitle)
	c.Series = truncateRunes(c.Series, maxCandidateField)
	c.Description = truncateRunes(c.Description, maxCandidateDesc)
	c.Publisher = truncateRunes(c.Publisher, maxCandidateField)
	c.Published = truncateRunes(c.Published, 64)
	c.Language = truncateRunes(c.Language, 64)
	c.ISBN = truncateRunes(c.ISBN, 32)
	c.ProviderID = truncateRunes(c.ProviderID, maxCandidateField)
	c.CoverURL = truncateRunes(c.CoverURL, maxCandidateURL)
	c.SourceURL = truncateRunes(c.SourceURL, maxCandidateURL)
	c.Webnovel = sanitizeWebnovelInfo(c.Webnovel)
	if len(c.Authors) > 10 {
		c.Authors = c.Authors[:10]
	}
	c.Authors = slices.Clone(c.Authors)
	for i := range c.Authors {
		c.Authors[i] = truncateRunes(c.Authors[i], maxCandidateAuthor)
	}
	if len(c.Tags) > 20 {
		c.Tags = c.Tags[:20]
	}
	c.Tags = slices.Clone(c.Tags)
	for i := range c.Tags {
		c.Tags[i] = truncateRunes(c.Tags[i], maxCandidateTag)
	}
	if len(c.Cover) > maxCoverBytes {
		c.Cover = nil
		c.CoverExt = ""
	}
	return c
}

func cloneCandidates(in []Candidate) []Candidate {
	out := make([]Candidate, len(in))
	for i, c := range in {
		c.Authors = slices.Clone(c.Authors)
		c.Tags = slices.Clone(c.Tags)
		c.Cover = slices.Clone(c.Cover)
		c.Webnovel = cloneWebnovelInfo(c.Webnovel)
		out[i] = c
	}
	return out
}

func candidatesSize(cands []Candidate) int {
	n := 0
	for _, c := range cands {
		n += len(c.Title) + len(c.Description) + len(c.Publisher) + len(c.Series) +
			len(c.CoverURL) + len(c.SourceURL) + len(c.ProviderID) + len(c.Cover) + 128
		for _, a := range c.Authors {
			n += len(a)
		}
		for _, t := range c.Tags {
			n += len(t)
		}
		if w := c.Webnovel; w != nil {
			n += 64
			if w.LatestChapter != nil {
				n += len(*w.LatestChapter)
			}
			if w.LatestUpdate != nil {
				n += len(*w.LatestUpdate)
			}
			if w.SourceUrl != nil {
				n += len(*w.SourceUrl)
			}
			if w.Status != nil {
				n += len(*w.Status)
			}
		}
	}
	return n
}

func searchCacheKey(id string, gen uint64, q Query) string {
	return strings.Join([]string{id, strconv.FormatUint(gen, 10), q.ISBN,
		strings.ToLower(strings.TrimSpace(q.Title)),
		strings.ToLower(strings.TrimSpace(q.Author))}, "\x00")
}

// providerSearchCached runs provider Search through the global semaphore and
// the short-TTL singleflight cache. timeout bounds the detached leader.
func (s *Service) providerSearchCached(ctx context.Context, e *providerEntry, q Query, timeout time.Duration) ([]Candidate, error) {
	key := searchCacheKey(e.desc.ID, s.providerGeneration(e.desc.ID), q)
	now := time.Now()
	s.runtimeMu.Lock()
	if s.searchCache == nil {
		s.searchCache = map[string]*searchCacheEntry{}
		s.searchInflight = map[string]*searchCall{}
	}
	if ent, ok := s.searchCache[key]; ok && now.Before(ent.expires) {
		cands, err := cloneCandidates(ent.cands), ent.err
		s.runtimeMu.Unlock()
		return cands, err
	}
	if call, ok := s.searchInflight[key]; ok {
		s.runtimeMu.Unlock()
		select {
		case <-call.done:
			return cloneCandidates(call.cands), call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &searchCall{done: make(chan struct{})}
	s.searchInflight[key] = call
	s.runtimeMu.Unlock()

	go func() {
		leaderCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
		defer cancel()
		cands, err := func() ([]Candidate, error) {
			release, aerr := s.acquireProviderCall(leaderCtx)
			if aerr != nil {
				return nil, aerr
			}
			defer release()
			found, serr := s.callProviderSearchSafely(leaderCtx, e.provider, e.desc.ID, q, e.secrets()...)
			if serr != nil {
				return nil, serr
			}
			return sanitizeCandidates(found), nil
		}()
		call.cands, call.err = cands, err
		s.runtimeMu.Lock()
		delete(s.searchInflight, key)
		if cacheableSearchErr(err) {
			ttl := searchCacheTTL
			size := candidatesSize(cands)
			if old, ok := s.searchCache[key]; ok {
				s.searchCacheBytes -= old.size
			}
			s.searchCache[key] = &searchCacheEntry{cands: cloneCandidates(cands), err: err, expires: time.Now().Add(ttl), size: size}
			s.searchCacheBytes += size
			for len(s.searchCache) > maxCacheEntries || s.searchCacheBytes > maxSearchCacheBytes {
				evicted := false
				for k, ent := range s.searchCache {
					if k == key {
						continue
					}
					s.searchCacheBytes -= ent.size
					delete(s.searchCache, k)
					evicted = true
					break
				}
				if !evicted {
					break
				}
			}
		}
		s.runtimeMu.Unlock()
		close(call.done)
	}()

	select {
	case <-call.done:
		return cloneCandidates(call.cands), call.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func cacheableSearchErr(err error) bool {
	// Only successes are cached: negative caching would starve the
	// consecutive-failure counter that triggers provider pauses, and a
	// cached context/pause error could poison later callers (F-41).
	return err == nil
}

// providerGetCached is providerSearchCached for Get detail lookups, so a
// Search-then-Get or repeated Apply does not re-hit the upstream (F-37).
func (s *Service) providerGetCached(ctx context.Context, e *providerEntry, providerID string, timeout time.Duration) (Candidate, error) {
	key := strings.Join([]string{e.desc.ID, strconv.FormatUint(s.providerGeneration(e.desc.ID), 10), providerID}, "\x00")
	s.runtimeMu.Lock()
	if s.getCache == nil {
		s.getCache = map[string]*getCacheEntry{}
		s.getInflight = map[string]*getCall{}
	}
	if ent, ok := s.getCache[key]; ok && time.Now().Before(ent.expires) {
		cand := cloneCandidates([]Candidate{ent.cand})[0]
		s.runtimeMu.Unlock()
		return cand, nil
	}
	if call, ok := s.getInflight[key]; ok {
		s.runtimeMu.Unlock()
		select {
		case <-call.done:
			return cloneCandidates([]Candidate{call.cand})[0], call.err
		case <-ctx.Done():
			return Candidate{}, ctx.Err()
		}
	}
	call := &getCall{done: make(chan struct{})}
	s.getInflight[key] = call
	s.runtimeMu.Unlock()

	go func() {
		leaderCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
		defer cancel()
		cand, err := func() (Candidate, error) {
			release, aerr := s.acquireProviderCall(leaderCtx)
			if aerr != nil {
				return Candidate{}, aerr
			}
			defer release()
			full, gerr := s.callProviderGetSafely(leaderCtx, e.provider, e.desc.ID, providerID, e.secrets()...)
			if gerr != nil {
				return Candidate{}, gerr
			}
			return sanitizeCandidate(full), nil
		}()
		call.cand, call.err = cand, err
		s.runtimeMu.Lock()
		delete(s.getInflight, key)
		if err == nil {
			size := candidatesSize([]Candidate{cand})
			if old, ok := s.getCache[key]; ok {
				s.getCacheBytes -= old.size
			}
			s.getCache[key] = &getCacheEntry{cand: cloneCandidates([]Candidate{cand})[0], expires: time.Now().Add(getCacheTTL), size: size}
			s.getCacheBytes += size
			for len(s.getCache) > maxCacheEntries || s.getCacheBytes > maxSearchCacheBytes {
				evicted := false
				for k, ent := range s.getCache {
					if k == key {
						continue
					}
					s.getCacheBytes -= ent.size
					delete(s.getCache, k)
					evicted = true
					break
				}
				if !evicted {
					break
				}
			}
		}
		s.runtimeMu.Unlock()
		close(call.done)
	}()

	select {
	case <-call.done:
		return cloneCandidates([]Candidate{call.cand})[0], call.err
	case <-ctx.Done():
		return Candidate{}, ctx.Err()
	}
}
