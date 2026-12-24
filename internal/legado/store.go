package legado

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"bookroom/internal/legado/domain"
	"bookroom/internal/netutil"
	"bookroom/internal/store"
)

type ruleSubLock struct {
	ch   chan struct{}
	refs int
}

// Repo persists Legado book sources, RuleSub subscriptions, and ReplaceRules in BookRoom's SQLite.
// Timestamp unit note (S3-18): all updated_at, update_ts, and next_retry_at columns in legado_*
// tables store Unix timestamps in seconds (time.Now().Unix()).
type Repo struct {
	st           *store.Store
	trustedHosts []string
	trustedGuard *netutil.Guard

	subMu    sync.Mutex
	subLocks map[string]*ruleSubLock

	// Monotonic counters exposed via DebugRefreshCounts for batch transaction / prepare tests.
	refreshTxCount      atomic.Int64
	refreshPrepareCount atomic.Int64
	refreshRowsAffected atomic.Int64
}

// NewRepo creates a Repo with optional BOOKROOM_TRUSTED_SOURCE_HOSTS allowlist.
func NewRepo(st *store.Store, trustedHosts []string) *Repo {
	return &Repo{
		st:           st,
		trustedHosts: trustedHosts,
		trustedGuard: netutil.MustGuard(netutil.Policy{
			AllowTrustedInternal: true,
			TrustedHosts:         trustedHosts,
		}),
		subLocks: make(map[string]*ruleSubLock),
	}
}

// IsURLTrusted reports whether rawURL's host/host:port matches BOOKROOM_TRUSTED_SOURCE_HOSTS.
func (r *Repo) IsURLTrusted(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return false
	}
	guard := r.trustedGuard
	if guard == nil {
		guard = netutil.MustGuard(netutil.Policy{
			AllowTrustedInternal: true,
			TrustedHosts:         r.trustedHosts,
		})
	}
	return guard.IsTrustedURL(u)
}

func (r *Repo) lockRuleSub(ctx context.Context, subID string) (func(), error) {
	r.subMu.Lock()
	if r.subLocks == nil {
		r.subLocks = make(map[string]*ruleSubLock)
	}
	entry, ok := r.subLocks[subID]
	if !ok {
		entry = &ruleSubLock{ch: make(chan struct{}, 1)}
		r.subLocks[subID] = entry
	}
	entry.refs++
	r.subMu.Unlock()

	releaseRef := func() {
		r.subMu.Lock()
		if cur, exists := r.subLocks[subID]; exists && cur == entry {
			cur.refs--
			if cur.refs <= 0 {
				delete(r.subLocks, subID)
			}
		}
		r.subMu.Unlock()
	}

	select {
	case entry.ch <- struct{}{}:
		return func() {
			<-entry.ch
			releaseRef()
		}, nil
	case <-ctx.Done():
		releaseRef()
		return nil, ctx.Err()
	}
}

// DebugRefreshCounts returns cumulative (txCount, prepareCount, rowsAffected) recorded by RefreshRuleSub.
func (r *Repo) DebugRefreshCounts() (txCount, prepareCount, rowsAffected int64) {
	return r.refreshTxCount.Load(), r.refreshPrepareCount.Load(), r.refreshRowsAffected.Load()
}

// sqlExecer abstracts *sql.DB and *sql.Tx so single and batched writes share one query path.
type sqlExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// UpsertSource saves or updates a Legado BookSource while preserving local enabled/order/cookies/variables when merging from a subscription.
func (r *Repo) UpsertSource(ctx context.Context, src BookSource, fromSub bool) (BookSource, error) {
	return r.upsertSourceWith(ctx, r.st.W, src, fromSub)
}

func (r *Repo) upsertSourceWith(ctx context.Context, exec sqlExecer, src BookSource, fromSub bool) (BookSource, error) {
	if err := src.Normalize(); err != nil {
		return BookSource{}, err
	}
	if !src.IsSupportedSource() {
		return BookSource{}, fmt.Errorf("legado: unsupported bookSourceType %d (only 0=text, 1=audio, and 3=file are supported)", src.BookSourceType)
	}
	if feat, ok := SourceRequiresBrowser(src); ok {
		return BookSource{}, fmt.Errorf("legado: source requires a browser/WebView capability (%s)", feat)
	}
	// Trust boundary invariant: manual imports (!fromSub) are NEVER trusted even if their URL
	// happens to target a host in BOOKROOM_TRUSTED_SOURCE_HOSTS. Only admin-managed trusted
	// RuleSub subscriptions can yield trusted sources, and only when their host also matches.
	if !fromSub {
		src.IsTrusted = false
	} else {
		src.IsTrusted = src.IsTrusted && r.IsURLTrusted(src.BookSourceURL)
	}
	rawJSON, err := json.Marshal(src)
	if err != nil {
		return BookSource{}, err
	}
	now := time.Now().Unix()
	enabledInt := boolToInt(src.Enabled)
	exploreInt := boolToInt(src.EnabledExplore)
	trustedInt := boolToInt(src.IsTrusted)
	hasLoginInt := boolToInt(src.HasLoginUI())
	hasLoginURLInt := boolToInt(src.HasLoginURL())

	if fromSub {
		_, err = exec.ExecContext(ctx, `
INSERT INTO legado_sources (
  source_id, book_source_url, book_source_name, book_source_group, book_source_type,
  custom_order, enabled, enabled_explore, is_trusted, sub_id, origin_sub_id, has_login_ui, has_login_url, weight,
  raw_json, respond_time, last_update_time, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(book_source_url) DO UPDATE SET
  book_source_name=excluded.book_source_name,
  book_source_group=CASE WHEN legado_sources.book_source_group='' THEN excluded.book_source_group ELSE legado_sources.book_source_group END,
  book_source_type=excluded.book_source_type,
  is_trusted=excluded.is_trusted,
  sub_id=excluded.sub_id,
  has_login_ui=excluded.has_login_ui,
  has_login_url=excluded.has_login_url,
  weight=excluded.weight,
  raw_json=excluded.raw_json,
  last_update_time=excluded.last_update_time,
  updated_at=excluded.updated_at
WHERE legado_sources.sub_id = excluded.sub_id
  OR (legado_sources.sub_id = '' AND legado_sources.origin_sub_id != '')
  OR (legado_sources.sub_id != '' AND NOT EXISTS (SELECT 1 FROM legado_rule_subs rs WHERE rs.id = legado_sources.sub_id))`,
			src.SourceID, src.BookSourceURL, src.BookSourceName, src.BookSourceGroup, src.BookSourceType,
			src.CustomOrder, enabledInt, exploreInt, trustedInt, src.SubID, src.SubID, hasLoginInt, hasLoginURLInt, src.Weight,
			string(rawJSON), src.RespondTime, src.LastUpdateTime, now)
	} else {
		_, err = exec.ExecContext(ctx, `
INSERT INTO legado_sources (
  source_id, book_source_url, book_source_name, book_source_group, book_source_type,
  custom_order, enabled, enabled_explore, is_trusted, sub_id, origin_sub_id, has_login_ui, has_login_url, weight,
  raw_json, respond_time, last_update_time, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(book_source_url) DO UPDATE SET
  book_source_name=excluded.book_source_name,
  book_source_group=excluded.book_source_group,
  book_source_type=excluded.book_source_type,
  custom_order=excluded.custom_order,
  enabled=excluded.enabled,
  enabled_explore=excluded.enabled_explore,
  is_trusted=excluded.is_trusted,
  has_login_ui=excluded.has_login_ui,
  has_login_url=excluded.has_login_url,
  weight=excluded.weight,
  raw_json=excluded.raw_json,
  last_update_time=excluded.last_update_time,
  updated_at=excluded.updated_at`,
			src.SourceID, src.BookSourceURL, src.BookSourceName, src.BookSourceGroup, src.BookSourceType,
			src.CustomOrder, enabledInt, exploreInt, trustedInt, src.SubID, src.SubID, hasLoginInt, hasLoginURLInt, src.Weight,
			string(rawJSON), src.RespondTime, src.LastUpdateTime, now)
	}
	if err != nil {
		return BookSource{}, err
	}
	return src, nil
}

// SourcePatch represents partial updates to a stored Legado source.
type SourcePatch struct {
	Enabled         *bool   `json:"enabled,omitempty"`
	EnabledExplore  *bool   `json:"enabledExplore,omitempty"`
	CustomOrder     *int    `json:"customOrder,omitempty"`
	BookSourceGroup *string `json:"bookSourceGroup,omitempty"`
	BookSourceName  *string `json:"bookSourceName,omitempty"`
}

// PatchSource applies partial metadata fields directly to indexed columns without altering
// is_trusted, sub_id, raw_json, cookies, or variables.
func (r *Repo) PatchSource(ctx context.Context, sourceID string, p SourcePatch) (*BookSource, error) {
	setCols := make([]string, 0, 6)
	args := make([]any, 0, 7)
	if p.Enabled != nil {
		setCols = append(setCols, "enabled = ?")
		args = append(args, boolToInt(*p.Enabled))
	}
	if p.EnabledExplore != nil {
		setCols = append(setCols, "enabled_explore = ?")
		args = append(args, boolToInt(*p.EnabledExplore))
	}
	if p.CustomOrder != nil {
		setCols = append(setCols, "custom_order = ?")
		args = append(args, *p.CustomOrder)
	}
	if p.BookSourceGroup != nil {
		setCols = append(setCols, "book_source_group = ?")
		args = append(args, strings.TrimSpace(*p.BookSourceGroup))
	}
	if p.BookSourceName != nil {
		if name := strings.TrimSpace(*p.BookSourceName); name != "" {
			setCols = append(setCols, "book_source_name = ?")
			args = append(args, name)
		}
	}
	if len(setCols) > 0 {
		setCols = append(setCols, "updated_at = ?")
		args = append(args, time.Now().Unix(), sourceID)
		q := `UPDATE legado_sources SET ` + strings.Join(setCols, ", ") + ` WHERE source_id = ?`
		res, err := r.st.W.ExecContext(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		if ra, _ := res.RowsAffected(); ra == 0 {
			return nil, nil
		}
	}
	return r.GetSource(ctx, sourceID)
}

// UpdateRespondTime records observed response latency in milliseconds for a source.
func (r *Repo) UpdateRespondTime(ctx context.Context, sourceID string, ms int64) error {
	_, err := r.st.W.ExecContext(ctx, `UPDATE legado_sources SET respond_time = ?, updated_at = ? WHERE source_id = ?`, ms, time.Now().Unix(), sourceID)
	return err
}

const bookVarKeyPrefix = "bookVar:"

// Persisted source-state bounds (F-29). JS could previously write
// unbounded variables/cookies, bloating the DB and every worker RPC that
// carries source state. Limits are enforced at the persistence boundary
// (and in the JS binding layer); oversized delta entries are skipped and
// legacy bloated maps are pruned deterministically, keeping known
// login/info keys first.
const (
	maxStateVariables     = 256
	maxStateVariableKey   = 256
	maxStateVariableValue = 256 << 10 // explore InfoMap envelope ceiling
	maxStateVariablesJSON = 512 << 10
	maxStateCookies       = 64
	maxStateCookieKey     = 255
	maxStateCookieValue   = 16 << 10
	maxStateCookiesJSON   = 64 << 10
	maxBookVarValue       = 64 << 10
	maxBookVarURL         = 4 << 10
)

func boundStateMap(in map[string]string, maxEntries, maxKey, maxValue, maxTotal int, priority func(string) bool) map[string]string {
	keys := make([]string, 0, len(in))
	for k := range in {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		pi, pj := priority != nil && priority(keys[i]), priority != nil && priority(keys[j])
		if pi != pj {
			return pi
		}
		return keys[i] < keys[j]
	})
	out := make(map[string]string, len(in))
	total := 2
	for _, k := range keys {
		v := in[k]
		if k == "" || len(k) > maxKey || len(v) > maxValue {
			continue
		}
		if len(out) >= maxEntries {
			break
		}
		entry := len(k) + len(v) + 8
		if total+entry > maxTotal {
			continue
		}
		total += entry
		out[k] = v
	}
	return out
}

func isPriorityStateVariable(k string) bool {
	switch k {
	case "sourceVariable", "loginHeader", "loginInfo", "exploreInfoMap":
		return true
	}
	return strings.HasPrefix(k, "v_")
}

// UpdateSourceState merges per-key runtime cookies and variables transactionally into SQLite,
// storing per-book variables (`bookVar:*`) in the bounded `legado_book_vars` table (LRU capped
// at MaxBookVarsPerSource) so concurrent source requests never overwrite each other's updates
// and `variables_json` never grows unbounded.
func (r *Repo) UpdateSourceState(ctx context.Context, sourceID string, delta SourceState) error {
	if sourceID == "" {
		return nil
	}
	if len(delta.Cookies) == 0 && len(delta.DeletedCookies) == 0 && len(delta.Variables) == 0 && len(delta.DeletedVariables) == 0 {
		return nil
	}
	tx, err := r.st.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var ckRaw, varRaw string
	err = tx.QueryRowContext(ctx, `SELECT cookies_json, variables_json FROM legado_sources WHERE source_id = ?`, sourceID).Scan(&ckRaw, &varRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	cookies := map[string]string{}
	_ = json.Unmarshal([]byte(ckRaw), &cookies)
	for _, k := range delta.DeletedCookies {
		delete(cookies, k)
	}
	for k, v := range delta.Cookies {
		if k != "" && len(k) <= maxStateCookieKey && len(v) <= maxStateCookieValue {
			cookies[k] = v
		}
	}

	vars := map[string]string{}
	_ = json.Unmarshal([]byte(varRaw), &vars)
	nowNano := time.Now().UnixNano()
	bookVarsTouched := false

	// Migrate any legacy bookVar:* keys out of variables_json into legado_book_vars.
	for k, v := range vars {
		if strings.HasPrefix(k, bookVarKeyPrefix) {
			bookURL := strings.TrimPrefix(k, bookVarKeyPrefix)
			delete(vars, k)
			if bookURL != "" && len(bookURL) <= maxBookVarURL && len(v) <= maxBookVarValue {
				if _, e := tx.ExecContext(ctx, `
INSERT INTO legado_book_vars (source_id, book_url, value, updated_at)
VALUES (?, ?, ?, ?)
ON CONFLICT(source_id, book_url) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`,
					sourceID, bookURL, v, nowNano); e != nil {
					return e
				}
				bookVarsTouched = true
			}
		}
	}

	for _, k := range delta.DeletedVariables {
		if strings.HasPrefix(k, bookVarKeyPrefix) {
			bookURL := strings.TrimPrefix(k, bookVarKeyPrefix)
			if _, e := tx.ExecContext(ctx, `DELETE FROM legado_book_vars WHERE source_id = ? AND book_url = ?`, sourceID, bookURL); e != nil {
				return e
			}
			continue
		}
		delete(vars, k)
	}
	for k, v := range delta.Variables {
		if k == "" {
			continue
		}
		if strings.HasPrefix(k, bookVarKeyPrefix) {
			bookURL := strings.TrimPrefix(k, bookVarKeyPrefix)
			if bookURL != "" && len(bookURL) <= maxBookVarURL && len(v) <= maxBookVarValue {
				if _, e := tx.ExecContext(ctx, `
INSERT INTO legado_book_vars (source_id, book_url, value, updated_at)
VALUES (?, ?, ?, ?)
ON CONFLICT(source_id, book_url) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`,
					sourceID, bookURL, v, nowNano); e != nil {
					return e
				}
				nowNano++
				bookVarsTouched = true
			}
			continue
		}
		if len(k) <= maxStateVariableKey && len(v) <= maxStateVariableValue {
			vars[k] = v
		}
	}
	vars = boundStateMap(vars, maxStateVariables, maxStateVariableKey, maxStateVariableValue, maxStateVariablesJSON, isPriorityStateVariable)
	cookies = boundStateMap(cookies, maxStateCookies, maxStateCookieKey, maxStateCookieValue, maxStateCookiesJSON, nil)

	if bookVarsTouched {
		if _, e := tx.ExecContext(ctx, `
DELETE FROM legado_book_vars
WHERE source_id = ?
  AND book_url NOT IN (
    SELECT book_url FROM legado_book_vars
    WHERE source_id = ?
    ORDER BY updated_at DESC
    LIMIT ?
  )`, sourceID, sourceID, MaxBookVarsPerSource); e != nil {
			return e
		}
	}

	ckJSON, _ := json.Marshal(cookies)
	if len(cookies) == 0 {
		ckJSON = []byte("{}")
	}
	varJSON, _ := json.Marshal(vars)
	if len(vars) == 0 {
		varJSON = []byte("{}")
	}
	if _, err := tx.ExecContext(ctx, `UPDATE legado_sources SET cookies_json = ?, variables_json = ?, updated_at = ? WHERE source_id = ?`,
		string(ckJSON), string(varJSON), time.Now().Unix(), sourceID); err != nil {
		return err
	}
	return tx.Commit()
}

// CatalogSourceMeta holds lightweight discover catalog metadata without unmarshaling full source JSON rules.
type CatalogSourceMeta struct {
	SourceID        string
	BookSourceName  string
	BookSourceGroup string
	BookSourceType  int
	EnabledExplore  bool
	IsTrusted       bool
	ExploreURL      string
	ExploreScreen   string
	JSLib           string
	Header          string
	HasLoginUI      bool
}

// ListCatalogSources lists source metadata needed by GET /api/v1/discover/catalog without decoding
// cookies, variables, search/toc/content rules, or large full source JSON blobs in Go heap.
func (r *Repo) ListCatalogSources(ctx context.Context, enabledOnly bool) ([]CatalogSourceMeta, error) {
	q := `SELECT
	  source_id,
	  book_source_name,
	  book_source_group,
	  book_source_type,
	  enabled_explore,
	  is_trusted,
	  COALESCE(CAST(json_extract(raw_json, '$.exploreUrl') AS TEXT), ''),
	  COALESCE(CAST(json_extract(raw_json, '$.exploreScreen') AS TEXT), ''),
	  COALESCE(CAST(json_extract(raw_json, '$.jsLib') AS TEXT), ''),
	  COALESCE(CAST(json_extract(raw_json, '$.header') AS TEXT), ''),
	  has_login_ui
	FROM legado_sources`
	if enabledOnly {
		q += ` WHERE enabled = 1`
	}
	q += ` ORDER BY custom_order ASC, book_source_name ASC`
	rows, err := r.st.R.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CatalogSourceMeta
	for rows.Next() {
		var m CatalogSourceMeta
		var explore, trusted, hasLogin int
		if err := rows.Scan(
			&m.SourceID,
			&m.BookSourceName,
			&m.BookSourceGroup,
			&m.BookSourceType,
			&explore,
			&trusted,
			&m.ExploreURL,
			&m.ExploreScreen,
			&m.JSLib,
			&m.Header,
			&hasLogin,
		); err != nil {
			return nil, err
		}
		m.EnabledExplore = explore == 1
		m.IsTrusted = trusted == 1
		m.HasLoginUI = hasLogin == 1
		out = append(out, m)
	}
	return out, rows.Err()
}

func escapeSQLLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

// buildSourceConditions compiles a SourceFilter into WHERE clauses and their args.
func buildSourceConditions(f SourceFilter) ([]string, []any, error) {
	conds := make([]string, 0, 3)
	args := make([]any, 0, 6)
	if f.EnabledOnly {
		conds = append(conds, "enabled = 1")
	}
	if f.SourceType != nil {
		conds = append(conds, "book_source_type = ?")
		args = append(args, *f.SourceType)
	}
	if f.SubID == "__manual__" {
		conds = append(conds, "sub_id = ''")
	} else if f.SubID != "" {
		conds = append(conds, "sub_id = ?")
		args = append(args, f.SubID)
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		pat := "%" + escapeSQLLike(q) + "%"
		conds = append(conds, `(book_source_name LIKE ? ESCAPE '\' OR book_source_url LIKE ? ESCAPE '\' OR book_source_group LIKE ? ESCAPE '\' OR source_id LIKE ? ESCAPE '\')`)
		args = append(args, pat, pat, pat, pat)
	}
	if group := strings.TrimSpace(f.Group); group != "" {
		conds = append(conds, sourceGroupTokenCond)
		args = append(args, "%"+escapeSQLLike(group)+"%", group)
	}
	if f.Filter != "" {
		cond, ok := sourceListFilterConds[f.Filter]
		if !ok {
			return nil, nil, fmt.Errorf("legado: unknown source filter %q", f.Filter)
		}
		conds = append(conds, cond)
	}
	return conds, args, nil
}

// ErrSourceIDListTooLarge is returned when a select-all query would materialise more rows than the cap.
var ErrSourceIDListTooLarge = errors.New("legado: source ID list exceeds 100000 rows")

const maxSourceIDListRows = 100_000

// ListSourceIDs returns the IDs of every source matching f, in the same order as ListSourcesSummary,
// without pagination. It backs "select all matching the current filter" in clients.
func (r *Repo) ListSourceIDs(ctx context.Context, f SourceFilter) ([]string, int, error) {
	conds, args, err := buildSourceConditions(f)
	if err != nil {
		return nil, 0, err
	}
	orderSQL, err := sourceSummaryOrderBy(f.Sort, f.Desc)
	if err != nil {
		return nil, 0, err
	}
	whereSQL := ""
	if len(conds) > 0 {
		whereSQL = " WHERE " + strings.Join(conds, " AND ")
	}
	var total int
	if err := r.st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM legado_sources`+whereSQL, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	if total > maxSourceIDListRows {
		return nil, total, ErrSourceIDListTooLarge
	}
	rows, err := r.st.R.QueryContext(ctx, `SELECT source_id FROM legado_sources`+whereSQL+` ORDER BY `+orderSQL, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	ids := make([]string, 0, total)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return ids, total, nil
}

// ListSourcesSummary returns a paginated slice of lightweight source metadata without scanning or
// decoding raw_json, cookies_json, or variables_json across non-matching rows.
func (r *Repo) ListSourcesSummary(ctx context.Context, f SourceFilter) (SourceSummaryPage, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	offset := max(f.Offset, 0)

	conds, args, err := buildSourceConditions(f)
	if err != nil {
		return SourceSummaryPage{}, err
	}
	orderSQL, err := sourceSummaryOrderBy(f.Sort, f.Desc)
	if err != nil {
		return SourceSummaryPage{}, err
	}

	whereSQL := ""
	if len(conds) > 0 {
		whereSQL = " WHERE " + strings.Join(conds, " AND ")
	}

	var total int
	if err := r.st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM legado_sources`+whereSQL, args...).Scan(&total); err != nil {
		return SourceSummaryPage{}, err
	}

	pageArgs := make([]any, 0, len(args)+2)
	pageArgs = append(pageArgs, args...)
	pageArgs = append(pageArgs, limit, offset)
	rows, err := r.st.R.QueryContext(ctx, `
SELECT source_id, book_source_url, book_source_name, book_source_group, book_source_type,
       custom_order, enabled, enabled_explore, is_trusted, sub_id, respond_time, has_login_ui
FROM legado_sources`+whereSQL+`
ORDER BY `+orderSQL+`
LIMIT ? OFFSET ?`, pageArgs...)
	if err != nil {
		return SourceSummaryPage{}, err
	}
	defer rows.Close()

	capHint := min(limit, max(total-offset, 0))
	items := make([]SourceSummary, 0, capHint)
	for rows.Next() {
		var it SourceSummary
		var enabled, explore, trusted, hasLogin int
		if err := rows.Scan(
			&it.SourceID, &it.BookSourceURL, &it.BookSourceName, &it.BookSourceGroup,
			&it.BookSourceType, &it.CustomOrder, &enabled, &explore, &trusted, &it.SubID,
			&it.RespondTime, &hasLogin,
		); err != nil {
			return SourceSummaryPage{}, err
		}
		it.Enabled = enabled == 1
		it.EnabledExplore = explore == 1
		it.IsTrusted = trusted == 1
		it.HasLoginUI = hasLogin == 1
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return SourceSummaryPage{}, err
	}
	return SourceSummaryPage{
		Items:  items,
		Total:  total,
		Limit:  limit,
		Offset: offset,
	}, nil
}

// sourceRowColumns are the legado_sources columns decoded by scanSourceRow; indexed columns override raw_json.
const sourceRowColumns = `source_id, book_source_name, enabled, enabled_explore, is_trusted, sub_id, custom_order, book_source_group, respond_time, raw_json, cookies_json, variables_json`

// scanSourceRow decodes one sourceRowColumns row; ok is false when raw_json is not a valid BookSource.
func scanSourceRow(row ruleSubScanner) (src BookSource, ok bool, err error) {
	var id, name, subID, group, raw, ckRaw, varRaw string
	var enabled, explore, trusted, order int
	var respondTime int64
	if err := row.Scan(&id, &name, &enabled, &explore, &trusted, &subID, &order, &group, &respondTime, &raw, &ckRaw, &varRaw); err != nil {
		return BookSource{}, false, err
	}
	if json.Unmarshal([]byte(raw), &src) != nil {
		return BookSource{}, false, nil
	}
	src.SourceID = id
	if name != "" {
		src.BookSourceName = name
	}
	src.Enabled = enabled == 1
	src.EnabledExplore = explore == 1
	src.IsTrusted = trusted == 1
	src.SubID = subID
	src.CustomOrder = order
	src.RespondTime = respondTime
	src.BookSourceGroup = group
	_ = json.Unmarshal([]byte(ckRaw), &src.Cookies)
	_ = json.Unmarshal([]byte(varRaw), &src.Variables)
	return src, true, nil
}

// ListSources lists stored Legado book sources ordered by custom_order, name.
func (r *Repo) ListSources(ctx context.Context, enabledOnly bool) ([]BookSource, error) {
	q := `SELECT ` + sourceRowColumns + ` FROM legado_sources`
	if enabledOnly {
		q += ` WHERE enabled = 1`
	}
	q += ` ORDER BY custom_order ASC, book_source_name ASC`
	rows, err := r.st.R.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BookSource
	for rows.Next() {
		src, ok, err := scanSourceRow(rows)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, src)
		}
	}
	return out, rows.Err()
}

// GetSource retrieves one Legado BookSource by sourceId (including persisted cookies and variables).
func (r *Repo) GetSource(ctx context.Context, sourceID string) (*BookSource, error) {
	var id, name, subID, group, raw, ckRaw, varRaw string
	var enabled, explore, trusted, order int
	var respondTime int64
	err := r.st.R.QueryRowContext(ctx, `
SELECT source_id, book_source_name, enabled, enabled_explore, is_trusted, sub_id, custom_order, book_source_group, respond_time, raw_json, cookies_json, variables_json
FROM legado_sources WHERE source_id = ?`, sourceID).Scan(&id, &name, &enabled, &explore, &trusted, &subID, &order, &group, &respondTime, &raw, &ckRaw, &varRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var src BookSource
	if err := json.Unmarshal([]byte(raw), &src); err != nil {
		return nil, err
	}
	src.SourceID = id
	if name != "" {
		src.BookSourceName = name
	}
	src.Enabled = enabled == 1
	src.EnabledExplore = explore == 1
	src.IsTrusted = trusted == 1
	src.SubID = subID
	src.CustomOrder = order
	src.RespondTime = respondTime
	src.BookSourceGroup = group
	_ = json.Unmarshal([]byte(ckRaw), &src.Cookies)
	_ = json.Unmarshal([]byte(varRaw), &src.Variables)
	if bvRows, berr := r.st.R.QueryContext(ctx, `SELECT book_url, value FROM legado_book_vars WHERE source_id = ? ORDER BY updated_at DESC LIMIT ?`, id, MaxBookVarsPerSource); berr == nil {
		defer bvRows.Close()
		for bvRows.Next() {
			var bURL, bVal string
			if bvRows.Scan(&bURL, &bVal) == nil && bURL != "" {
				if src.Variables == nil {
					src.Variables = map[string]string{}
				}
				src.Variables[bookVarKeyPrefix+bURL] = bVal
			}
		}
	}
	return &src, nil
}

// DeleteSource deletes a Legado BookSource by sourceId, its per-book variables,
// and invalidates ETag/SHA caches of any RuleSubs whose conflicted URLs pointed to this row.
func (r *Repo) DeleteSource(ctx context.Context, sourceID string) error {
	tx, err := r.st.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var bookURL string
	_ = tx.QueryRowContext(ctx, `SELECT book_source_url FROM legado_sources WHERE source_id = ?`, sourceID).Scan(&bookURL)

	if _, err := tx.ExecContext(ctx, `DELETE FROM legado_book_vars WHERE source_id = ?`, sourceID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM legado_sources WHERE source_id = ?`, sourceID); err != nil {
		return err
	}
	if bookURL != "" {
		if err := invalidateSubConflictsForURLs(ctx, tx, []string{bookURL}, ""); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// BatchImportError reports one invalid item encountered during partial batch import.
type BatchImportError struct {
	Index int    `json:"index"`
	Name  string `json:"name,omitempty"`
	Error string `json:"error"`
}

// RuleSubRefreshResult summarizes a worker-fetched RuleSub refresh.
type RuleSubRefreshResult struct {
	Imported    int                `json:"imported"`
	Updated     int                `json:"updated"`
	Unchanged   int                `json:"unchanged"`
	Duplicates  int                `json:"duplicates"`
	Conflicts   int                `json:"conflicts"`
	Pruned      int                `json:"pruned"`
	Skipped     int                `json:"skipped,omitempty"`
	NotModified bool               `json:"notModified,omitempty"`
	Failed      int                `json:"failed,omitempty"`
	Errors      []BatchImportError `json:"errors,omitempty"`
	// OrphanedEnabled lists sources still enabled but removed from the feed; never deleted implicitly.
	OrphanedEnabled      []string `json:"orphanedEnabled,omitempty"`
	OrphanedEnabledCount int      `json:"orphanedEnabledCount,omitempty"`
}

func trimBOMJSONBytes(raw []byte) []byte {
	b := bytes.TrimSpace(raw)
	b = bytes.TrimPrefix(b, []byte("\xEF\xBB\xBF"))
	return bytes.TrimSpace(b)
}

func streamJSONArrayElements(trimmed []byte, arrayErrPrefix string, visit func(idx int, rawElem json.RawMessage)) error {
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("%s: %w", arrayErrPrefix, err)
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '[' {
		return fmt.Errorf("%s: expected '['", arrayErrPrefix)
	}
	i := 0
	for dec.More() {
		var elem json.RawMessage
		if err := dec.Decode(&elem); err != nil {
			return fmt.Errorf("%s: %w", arrayErrPrefix, err)
		}
		visit(i, elem)
		i++
	}
	if _, err := dec.Token(); err != nil {
		return fmt.Errorf("%s: %w", arrayErrPrefix, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return fmt.Errorf("%s: unexpected trailing JSON data", arrayErrPrefix)
	}
	return nil
}

// ParseBookSourcesPartial parses a single BookSource object or JSON array element-by-element
// in streaming byte mode without creating full-feed string or RawMessage slices.
func ParseBookSourcesPartial(raw []byte) ([]BookSource, []BatchImportError, error) {
	trimmed := trimBOMJSONBytes(raw)
	if len(trimmed) == 0 {
		return nil, nil, errors.New("empty Legado BookSource JSON")
	}
	var valid []BookSource
	var itemErrs []BatchImportError
	parseOne := func(i int, elem []byte) {
		var src BookSource
		if err := json.Unmarshal(elem, &src); err != nil {
			itemErrs = append(itemErrs, BatchImportError{Index: i, Error: err.Error()})
			return
		}
		if err := src.Normalize(); err != nil {
			itemErrs = append(itemErrs, BatchImportError{Index: i, Name: src.BookSourceName, Error: err.Error()})
			return
		}
		if !src.IsSupportedSource() {
			itemErrs = append(itemErrs, BatchImportError{
				Index: i,
				Name:  src.BookSourceName,
				Error: fmt.Sprintf("unsupported bookSourceType %d (only 0=text, 1=audio, and 3=file are supported)", src.BookSourceType),
			})
			return
		}
		if feat, ok := domain.DetectBrowserFeatureInSourceJSON(elem); ok {
			itemErrs = append(itemErrs, BatchImportError{
				Index: i,
				Name:  src.BookSourceName,
				Error: fmt.Sprintf("source requires a browser/WebView capability (%s)", feat),
			})
			return
		}
		src.OrigIndex = i
		valid = append(valid, src)
	}
	switch trimmed[0] {
	case '[':
		if err := streamJSONArrayElements(trimmed, "invalid Legado BookSource JSON array", func(idx int, elem json.RawMessage) {
			parseOne(idx, elem)
		}); err != nil {
			return nil, nil, err
		}
	case '{':
		parseOne(0, trimmed)
	default:
		return nil, nil, errors.New("expected Legado BookSource JSON object or array")
	}
	return valid, itemErrs, nil
}

// ParseReplaceRulesPartial parses a ReplaceRule JSON object or array element-by-element
// in streaming byte mode without full-feed string copies.
func ParseReplaceRulesPartial(raw []byte) ([]ReplaceRule, []BatchImportError, error) {
	trimmed := trimBOMJSONBytes(raw)
	if len(trimmed) == 0 {
		return nil, nil, errors.New("empty ReplaceRule JSON")
	}
	var valid []ReplaceRule
	var itemErrs []BatchImportError
	parseOne := func(i int, elem []byte) {
		rules, err := ParseReplaceRulesJSON(elem)
		if err != nil {
			itemErrs = append(itemErrs, BatchImportError{Index: i, Error: err.Error()})
			return
		}
		for _, rl := range rules {
			if strings.TrimSpace(rl.Pattern) == "" {
				itemErrs = append(itemErrs, BatchImportError{Index: i, Name: rl.Name, Error: "replace rule pattern is required"})
				continue
			}
			rl.OrigIndex = i
			valid = append(valid, rl)
		}
	}
	switch trimmed[0] {
	case '[':
		if err := streamJSONArrayElements(trimmed, "invalid ReplaceRule JSON array", func(idx int, elem json.RawMessage) {
			parseOne(idx, elem)
		}); err != nil {
			return nil, nil, err
		}
	case '{':
		parseOne(0, trimmed)
	default:
		return nil, nil, errors.New("expected ReplaceRule JSON object or array")
	}
	return valid, itemErrs, nil
}

// UpsertRuleSub saves a RuleSub subscription.
// Respects explicit sub.IsTrusted=false; IsTrusted=true is granted ONLY when both requested
// by the admin and matched by BOOKROOM_TRUSTED_SOURCE_HOSTS.
func (r *Repo) UpsertRuleSub(ctx context.Context, sub RuleSub) (RuleSub, error) {
	sub.URL = strings.TrimSpace(sub.URL)
	sub.Name = strings.TrimSpace(sub.Name)
	if sub.URL == "" {
		return RuleSub{}, errors.New("legado: rule sub url is required")
	}
	parsedSubURL, perr := url.Parse(sub.URL)
	if perr != nil || parsedSubURL.Host == "" || parsedSubURL.User != nil ||
		(parsedSubURL.Scheme != "http" && parsedSubURL.Scheme != "https") {
		return RuleSub{}, errors.New("legado: rule sub url must be an http(s) URL without userinfo")
	}
	if sub.IsTrusted && parsedSubURL.Scheme != "https" && !r.IsURLTrusted(sub.URL) {
		// Trusted feeds must be https, except operator trusted-host internal
		// feeds (e.g. http://bookroom-search:8080) which are the intended
		// deployment形态 (F-24).
		return RuleSub{}, errors.New("legado: trusted rule sub url must be https or a trusted host")
	}
	if sub.Name == "" {
		sub.Name = sub.URL
	}
	hadExplicitID := sub.ID != ""
	defaultEnabled := true
	if sub.DefaultEnabled != nil {
		defaultEnabled = *sub.DefaultEnabled
	} else if sub.AutoUpdate && parsedSubURL.Scheme != "https" && !r.IsURLTrusted(sub.URL) {
		// Plain-http auto-updating feeds are unauthenticated supply chain:
		// new sources from them start disabled unless admin explicitly
		// opts in via defaultEnabled=true (F-24).
		defaultEnabled = false
	}
	sub.DefaultEnabled = &defaultEnabled
	sub.IsTrusted = sub.IsTrusted && r.IsURLTrusted(sub.URL)
	existingByURL, err := r.getRuleSubByURL(ctx, sub.URL)
	if err != nil {
		return RuleSub{}, err
	}
	if !hadExplicitID && existingByURL != nil {
		sub.ID = existingByURL.ID
	} else if sub.ID == "" {
		sub.ID = "sub_" + uuid.NewString()[:8]
	}
	if sub.ID != "" {
		existing, err := r.getRuleSub(ctx, sub.ID)
		if err != nil {
			return RuleSub{}, err
		}
		if existing != nil {
			if existingByURL != nil && existingByURL.ID != existing.ID {
				return RuleSub{}, fmt.Errorf("legado: rule sub url %q already exists (id=%s): %w", sub.URL, existingByURL.ID, domain.ErrConflict)
			}
			invalidateETag := sub.URL != existing.URL || sub.Type != existing.Type || sub.JS != existing.JS || sub.IsTrusted != existing.IsTrusted
			etag := existing.ETag
			bodySHA := existing.BodySHA256
			lastErr := existing.LastError
			failCnt := existing.FailCount
			nextRetry := existing.NextRetryAt
			if invalidateETag {
				etag, bodySHA, lastErr, failCnt, nextRetry = "", "", "", 0, 0
			}
			now := time.Now().Unix()
			if _, err := r.st.W.ExecContext(ctx, `
UPDATE legado_rule_subs
SET name = ?, url = ?, type = ?, custom_order = ?, auto_update = ?, update_interval = ?, silent_update = ?,
    js = ?, show_rule = ?, source_url = ?, is_trusted = ?, default_enabled = ?,
    etag = ?, body_sha256 = ?, last_error = ?, fail_count = ?, next_retry_at = ?, updated_at = ?
WHERE id = ?`,
				sub.Name, sub.URL, sub.Type, sub.CustomOrder, boolToInt(sub.AutoUpdate),
				sub.UpdateInterval, boolToInt(sub.SilentUpdate), sub.JS, sub.ShowRule,
				sub.SourceURL, boolToInt(sub.IsTrusted), boolToInt(defaultEnabled),
				etag, bodySHA, lastErr, failCnt, nextRetry, now, sub.ID); err != nil {
				return RuleSub{}, err
			}
			if !sub.IsTrusted || sub.URL != existing.URL {
				// Trust revoked or feed moved: child sources lose trusted
				// status immediately, not at next refresh (F-24残留).
				if err := r.downgradeSubSourceTrust(ctx, sub.ID); err != nil {
					return RuleSub{}, err
				}
			}
			saved, err := r.getRuleSub(ctx, sub.ID)
			if err != nil || saved == nil {
				return sub, err
			}
			return *saved, nil
		}
	}
	if existingByURL != nil {
		return RuleSub{}, fmt.Errorf("legado: rule sub url %q already exists (id=%s): %w", sub.URL, existingByURL.ID, domain.ErrConflict)
	}
	now := time.Now().Unix()
	err = r.st.W.QueryRowContext(ctx, `
INSERT INTO legado_rule_subs (
  id, name, url, type, custom_order, auto_update, update_ts, update_interval, silent_update,
  js, show_rule, source_url, is_trusted, default_enabled, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING id`,
		sub.ID, sub.Name, sub.URL, sub.Type, sub.CustomOrder, boolToInt(sub.AutoUpdate),
		sub.Update, sub.UpdateInterval, boolToInt(sub.SilentUpdate), sub.JS, sub.ShowRule,
		sub.SourceURL, boolToInt(sub.IsTrusted), boolToInt(defaultEnabled), now).Scan(&sub.ID)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique constraint") {
			return RuleSub{}, fmt.Errorf("legado: rule sub url %q already exists: %w", sub.URL, domain.ErrConflict)
		}
		return RuleSub{}, err
	}
	if saved, err := r.getRuleSub(ctx, sub.ID); err == nil && saved != nil {
		return *saved, nil
	}
	return sub, nil
}

func (r *Repo) getRuleSubByURL(ctx context.Context, rawURL string) (*RuleSub, error) {
	row := r.st.R.QueryRowContext(ctx, `
SELECT id, name, url, type, custom_order, auto_update, update_ts, update_interval, silent_update,
       js, show_rule, source_url, is_trusted, default_enabled,
       etag, body_sha256, last_error, fail_count, next_retry_at
FROM legado_rule_subs WHERE url = ?`, rawURL)
	s, err := scanRuleSub(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// ListRuleSubs returns all configured RuleSub records.
func (r *Repo) ListRuleSubs(ctx context.Context) ([]RuleSub, error) {
	rows, err := r.st.R.QueryContext(ctx, `
SELECT id, name, url, type, custom_order, auto_update, update_ts, update_interval, silent_update,
       js, show_rule, source_url, is_trusted, default_enabled,
       etag, body_sha256, last_error, fail_count, next_retry_at
FROM legado_rule_subs ORDER BY custom_order ASC, name ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RuleSub
	for rows.Next() {
		s, err := scanRuleSub(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (r *Repo) getRuleSub(ctx context.Context, subID string) (*RuleSub, error) {
	row := r.st.R.QueryRowContext(ctx, `
SELECT id, name, url, type, custom_order, auto_update, update_ts, update_interval, silent_update,
       js, show_rule, source_url, is_trusted, default_enabled,
       etag, body_sha256, last_error, fail_count, next_retry_at
FROM legado_rule_subs WHERE id = ?`, subID)
	s, err := scanRuleSub(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &s, nil
}

type ruleSubScanner interface {
	Scan(dest ...any) error
}

func scanRuleSub(row ruleSubScanner) (RuleSub, error) {
	var s RuleSub
	var autoUp, silentUp, trusted, defEnabled int
	if err := row.Scan(&s.ID, &s.Name, &s.URL, &s.Type, &s.CustomOrder, &autoUp, &s.Update,
		&s.UpdateInterval, &silentUp, &s.JS, &s.ShowRule, &s.SourceURL, &trusted, &defEnabled,
		&s.ETag, &s.BodySHA256, &s.LastError, &s.FailCount, &s.NextRetryAt); err != nil {
		return RuleSub{}, err
	}
	s.AutoUpdate = autoUp == 1
	s.SilentUpdate = silentUp == 1
	s.IsTrusted = trusted == 1
	de := defEnabled == 1
	s.DefaultEnabled = &de
	return s, nil
}

// DeleteRuleSub deletes a RuleSub subscription by id without removing its imported sources.
func (r *Repo) DeleteRuleSub(ctx context.Context, id string) error {
	_, err := r.DeleteRuleSubWithOptions(ctx, id, false)
	return err
}

// DeleteRuleSubWithOptions deletes a RuleSub subscription and always detaches remaining sources
// by clearing sub_id. When cleanupSources is true, it deletes exclusive disabled sources
// originally inserted by this subscription (origin_sub_id = id AND enabled = 0) while keeping
// manually added sources (empty origin_sub_id) and URLs shared with other active subscriptions,
// invalidating ETag/SHA caches on any conflicting subscriptions pointing to affected URLs.
func (r *Repo) DeleteRuleSubWithOptions(ctx context.Context, id string, cleanupSources bool) (int64, error) {
	tx, err := r.st.W.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	var deletedSources int64
	if cleanupSources {
		rows, err := tx.QueryContext(ctx, `
SELECT source_id, book_source_url
FROM legado_sources
WHERE sub_id = ? AND origin_sub_id = ? AND enabled = 0`, id, id)
		if err != nil {
			return 0, err
		}
		type candRow struct {
			id  string
			url string
		}
		var cands []candRow
		var candURLs []string
		for rows.Next() {
			var c candRow
			if err := rows.Scan(&c.id, &c.url); err != nil {
				_ = rows.Close()
				return 0, err
			}
			cands = append(cands, c)
			candURLs = append(candURLs, c.url)
		}
		if err := rows.Close(); err != nil {
			return 0, err
		}
		if err := rows.Err(); err != nil {
			return 0, err
		}
		if len(cands) > 0 {
			sharedSet, err := findSharedConflictURLs(ctx, tx, candURLs, id)
			if err != nil {
				return 0, err
			}
			var deletableIDs, sharedURLs []string
			for _, c := range cands {
				if sharedSet[c.url] {
					sharedURLs = append(sharedURLs, c.url)
				} else {
					deletableIDs = append(deletableIDs, c.id)
				}
			}
			if len(sharedURLs) > 0 {
				if err := invalidateSubConflictsForURLs(ctx, tx, sharedURLs, id); err != nil {
					return 0, err
				}
			}
			delCnt, err := deleteSourcesAndVarsByID(ctx, tx, deletableIDs)
			if err != nil {
				return 0, err
			}
			deletedSources = int64(delCnt)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE legado_sources SET sub_id = '', is_trusted = 0,
		raw_json = json_set(raw_json, '$.isTrusted', json('false')) WHERE sub_id = ?`, id); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM legado_rule_sub_conflicts WHERE sub_id = ?`, id); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM legado_rule_subs WHERE id = ?`, id); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if deletedSources > 0 {
		_ = r.st.CheckpointWALTruncate(ctx)
	}
	return deletedSources, nil
}

// downgradeSubSourceTrust clears persisted is_trusted for every source owned
// by subID (column + raw_json), so residual trust cannot outlive the
// subscription state that granted it (F-24).
func (r *Repo) downgradeSubSourceTrust(ctx context.Context, subID string) error {
	_, err := r.st.W.ExecContext(ctx, `UPDATE legado_sources SET is_trusted = 0,
		raw_json = json_set(raw_json, '$.isTrusted', json('false'))
		WHERE sub_id = ? AND is_trusted = 1`, subID)
	return err
}

// reconcileSubSourceTrust downgrades (never upgrades) child sources whose
// persisted trust no longer matches effectiveSub + current trusted hosts.
// Used on 304 / unchanged-body refresh paths that otherwise skip re-import.
func (r *Repo) reconcileSubSourceTrust(ctx context.Context, effectiveSub RuleSub) error {
	rows, err := r.st.R.QueryContext(ctx,
		`SELECT source_id, book_source_url FROM legado_sources WHERE sub_id = ? AND is_trusted = 1`, effectiveSub.ID)
	if err != nil {
		return err
	}
	var stale []string
	for rows.Next() {
		var id, bookURL string
		if err := rows.Scan(&id, &bookURL); err != nil {
			_ = rows.Close()
			return err
		}
		if !effectiveSub.IsTrusted || !r.IsURLTrusted(bookURL) {
			stale = append(stale, id)
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for start := 0; start < len(stale); start += ruleSubChunkSize {
		batch := stale[start:min(start+ruleSubChunkSize, len(stale))]
		ph := strings.Repeat("?,", len(batch))
		ph = ph[:len(ph)-1]
		args := make([]any, 0, len(batch))
		for _, id := range batch {
			args = append(args, id)
		}
		if _, err := r.st.W.ExecContext(ctx, `UPDATE legado_sources SET is_trusted = 0,
			raw_json = json_set(raw_json, '$.isTrusted', json('false'))
			WHERE source_id IN (`+ph+`)`, args...); err != nil {
			return err
		}
	}
	return nil
}

func (r *Repo) recordRuleSubFailure(ctx context.Context, subID string, prevFailCount int, cause error) {
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	nextFail := prevFailCount + 1
	shift := min(nextFail-1, 3)
	backoff := min((20*time.Minute)<<shift, 2*time.Hour)
	now := time.Now().Unix()
	nextRetry := now + int64(backoff.Seconds())
	errMsg := ""
	if cause != nil {
		errMsg = cause.Error()
		if len(errMsg) > 512 {
			cut := 512
			for cut > 0 && (errMsg[cut]&0xC0) == 0x80 {
				cut--
			}
			errMsg = strings.TrimSpace(errMsg[:cut]) + "…"
		}
	}
	_, _ = r.st.W.ExecContext(wctx, `
UPDATE legado_rule_subs
SET last_error = ?, fail_count = ?, next_retry_at = ?, updated_at = ?
WHERE id = ?`,
		errMsg, nextFail, nextRetry, now, subID)
}

type preparedSubSourceRow struct {
	src            BookSource
	rawJSON        string
	enabledInt     int
	exploreInt     int
	trustedInt     int
	hasLoginInt    int
	hasLoginURLInt int
}

const upsertSubSourceSQL = `
INSERT INTO legado_sources (
  source_id, book_source_url, book_source_name, book_source_group, book_source_type,
  custom_order, enabled, enabled_explore, is_trusted, sub_id, origin_sub_id, has_login_ui, has_login_url, weight,
  raw_json, respond_time, last_update_time, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(book_source_url) DO UPDATE SET
  book_source_name=excluded.book_source_name,
  book_source_group=CASE WHEN legado_sources.book_source_group='' THEN excluded.book_source_group ELSE legado_sources.book_source_group END,
  book_source_type=excluded.book_source_type,
  is_trusted=excluded.is_trusted,
  sub_id=excluded.sub_id,
  has_login_ui=excluded.has_login_ui,
  has_login_url=excluded.has_login_url,
  weight=excluded.weight,
  raw_json=excluded.raw_json,
  last_update_time=excluded.last_update_time,
  updated_at=excluded.updated_at
WHERE
  (
    legado_sources.sub_id = excluded.sub_id
    OR (legado_sources.sub_id = '' AND legado_sources.origin_sub_id != '')
    OR (legado_sources.sub_id != '' AND NOT EXISTS (SELECT 1 FROM legado_rule_subs rs WHERE rs.id = legado_sources.sub_id))
  )
  AND (
    legado_sources.book_source_name IS NOT excluded.book_source_name
    OR (legado_sources.book_source_group = '' AND excluded.book_source_group != '')
    OR legado_sources.book_source_type IS NOT excluded.book_source_type
    OR legado_sources.is_trusted IS NOT excluded.is_trusted
    OR legado_sources.sub_id IS NOT excluded.sub_id
    OR legado_sources.has_login_ui IS NOT excluded.has_login_ui
    OR legado_sources.has_login_url IS NOT excluded.has_login_url
    OR legado_sources.weight IS NOT excluded.weight
    OR legado_sources.raw_json IS NOT excluded.raw_json
    OR legado_sources.last_update_time IS NOT excluded.last_update_time
  )`

const ruleSubChunkSize = 500

const upsertReplaceRuleSQL = `
INSERT INTO legado_replace_rules (
  id, name, group_name, pattern, replacement, scope, scope_title, scope_content,
  exclude_scope, is_enabled, is_regex, timeout_ms, custom_order, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
  name=excluded.name, group_name=excluded.group_name, pattern=excluded.pattern,
  replacement=excluded.replacement, scope=excluded.scope, scope_title=excluded.scope_title,
  scope_content=excluded.scope_content, exclude_scope=excluded.exclude_scope,
  is_enabled=excluded.is_enabled, is_regex=excluded.is_regex, timeout_ms=excluded.timeout_ms,
  custom_order=excluded.custom_order, updated_at=excluded.updated_at
WHERE
  legado_replace_rules.name IS NOT excluded.name
  OR legado_replace_rules.group_name IS NOT excluded.group_name
  OR legado_replace_rules.pattern IS NOT excluded.pattern
  OR legado_replace_rules.replacement IS NOT excluded.replacement
  OR legado_replace_rules.scope IS NOT excluded.scope
  OR legado_replace_rules.scope_title IS NOT excluded.scope_title
  OR legado_replace_rules.scope_content IS NOT excluded.scope_content
  OR legado_replace_rules.exclude_scope IS NOT excluded.exclude_scope
  OR legado_replace_rules.is_enabled IS NOT excluded.is_enabled
  OR legado_replace_rules.is_regex IS NOT excluded.is_regex
  OR legado_replace_rules.timeout_ms IS NOT excluded.timeout_ms
  OR legado_replace_rules.custom_order IS NOT excluded.custom_order`

// RefreshRuleSub fetches and optionally JS-transforms a RuleSub strictly through fetchSub
// (executed inside the isolated legado-worker subprocess — never in the main server process).
func (r *Repo) RefreshRuleSub(ctx context.Context, subID string, fetchSub func(context.Context, RuleSub) ([]byte, error)) (RuleSubRefreshResult, error) {
	if fetchSub == nil {
		return RuleSubRefreshResult{}, errors.New("legado: worker fetcher is required for RuleSub refresh")
	}
	return r.RefreshRuleSubConditional(ctx, subID, func(ctx context.Context, sub RuleSub) (RuleSubFetchResult, error) {
		raw, err := fetchSub(ctx, sub)
		if err != nil {
			return RuleSubFetchResult{}, err
		}
		return RuleSubFetchResult{Raw: raw}, nil
	})
}

// RefreshRuleSubConditional fetches a RuleSub with HTTP ETag / SHA-256 skip, per-sub mutual
// exclusion, failure exponential backoff, pre-transaction deduplication & marshaling,
// ownership protection across subs, and chunked (~500-row) prepared SQLite transactions.
func (r *Repo) RefreshRuleSubConditional(ctx context.Context, subID string, fetchSub func(context.Context, RuleSub) (RuleSubFetchResult, error)) (RuleSubRefreshResult, error) {
	return r.RefreshRuleSubConditionalWithOptions(ctx, subID, fetchSub, RuleSubRefreshOptions{})
}

// RefreshRuleSubConditionalWithOptions performs conditional RuleSub refresh with optional removal pruning.
func (r *Repo) RefreshRuleSubConditionalWithOptions(
	ctx context.Context,
	subID string,
	fetchSub func(context.Context, RuleSub) (RuleSubFetchResult, error),
	opts RuleSubRefreshOptions,
) (RuleSubRefreshResult, error) {
	if fetchSub == nil {
		return RuleSubRefreshResult{}, errors.New("legado: worker fetcher is required for RuleSub refresh")
	}
	unlock, err := r.lockRuleSub(ctx, subID)
	if err != nil {
		return RuleSubRefreshResult{}, err
	}
	defer unlock()

	sub, err := r.getRuleSub(ctx, subID)
	if err != nil {
		return RuleSubRefreshResult{}, err
	}
	if sub == nil {
		return RuleSubRefreshResult{}, errors.New("rule sub not found")
	}
	effectiveSub := *sub
	effectiveSub.IsTrusted = sub.IsTrusted && r.IsURLTrusted(sub.URL)
	fetchRes, err := fetchSub(ctx, effectiveSub)
	if err != nil {
		r.recordRuleSubFailure(ctx, sub.ID, sub.FailCount, err)
		return RuleSubRefreshResult{}, err
	}

	now := time.Now().Unix()
	finalETag := strings.TrimSpace(fetchRes.ETag)
	if finalETag == "" {
		finalETag = sub.ETag
	}
	if fetchRes.NotModified {
		if err := r.reconcileSubSourceTrust(ctx, effectiveSub); err != nil {
			return RuleSubRefreshResult{}, err
		}
		if _, err := r.st.W.ExecContext(ctx, `
UPDATE legado_rule_subs
SET update_ts = ?, etag = ?, is_trusted = ?, last_error = '', fail_count = 0, next_retry_at = 0, updated_at = ?
WHERE id = ?`, now, finalETag, boolToInt(effectiveSub.IsTrusted), now, sub.ID); err != nil {
			return RuleSubRefreshResult{}, err
		}
		return RuleSubRefreshResult{NotModified: true}, nil
	}

	raw := fetchRes.Raw
	sum := sha256.Sum256(raw)
	bodySHA := hex.EncodeToString(sum[:])
	if !opts.PruneRemoved && bodySHA != "" && bodySHA == sub.BodySHA256 && sub.Update > 0 && effectiveSub.IsTrusted == sub.IsTrusted && sub.FailCount == 0 {
		if err := r.reconcileSubSourceTrust(ctx, effectiveSub); err != nil {
			return RuleSubRefreshResult{}, err
		}
		if _, err := r.st.W.ExecContext(ctx, `
UPDATE legado_rule_subs
SET update_ts = ?, etag = ?, is_trusted = ?, last_error = '', fail_count = 0, next_retry_at = 0, updated_at = ?
WHERE id = ?`, now, finalETag, boolToInt(effectiveSub.IsTrusted), now, sub.ID); err != nil {
			return RuleSubRefreshResult{}, err
		}
		return RuleSubRefreshResult{NotModified: true}, nil
	}

	defaultEnabled := sub.DefaultEnabled == nil || *sub.DefaultEnabled
	var out RuleSubRefreshResult
	switch sub.Type {
	case 1: // RSS/subscribe sources — validated as JSON and safely skipped (text books only).
		var anyJSON any
		if err := json.Unmarshal(raw, &anyJSON); err != nil {
			r.recordRuleSubFailure(ctx, sub.ID, sub.FailCount, err)
			return RuleSubRefreshResult{}, err
		}
		if _, err := r.st.W.ExecContext(ctx, `
UPDATE legado_rule_subs
SET update_ts = ?, etag = ?, body_sha256 = ?, last_error = '', fail_count = 0, next_retry_at = 0, updated_at = ?
WHERE id = ?`, now, finalETag, bodySHA, now, sub.ID); err != nil {
			return RuleSubRefreshResult{}, err
		}
	case 3: // ReplaceRules (pre-validated outside tx, then single batch tx + single prepared stmt)
		rules, itemErrs, err := ParseReplaceRulesPartial(raw)
		if err != nil {
			r.recordRuleSubFailure(ctx, sub.ID, sub.FailCount, err)
			return RuleSubRefreshResult{}, err
		}
		out.Errors = append(out.Errors, itemErrs...)
		prepared := make([]ReplaceRule, 0, len(rules))
		seenRuleKey := make(map[string]int, len(rules))
		for _, rl := range rules {
			if strings.TrimSpace(rl.Pattern) == "" {
				out.Errors = append(out.Errors, BatchImportError{Index: rl.OrigIndex, Name: rl.Name, Error: "replace rule pattern is required"})
				continue
			}
			if len(rl.Pattern) > maxReplacePatternBytes {
				out.Errors = append(out.Errors, BatchImportError{Index: rl.OrigIndex, Name: rl.Name, Error: fmt.Sprintf("replace rule pattern exceeds %d bytes", maxReplacePatternBytes)})
				continue
			}
			if len(rl.Replacement) > maxReplaceReplBytes {
				out.Errors = append(out.Errors, BatchImportError{Index: rl.OrigIndex, Name: rl.Name, Error: fmt.Sprintf("replace rule replacement exceeds %d bytes", maxReplaceReplBytes)})
				continue
			}
			if rl.Name == "" {
				rl.Name = rl.Pattern
			}
			if rl.ID == "" {
				k := rl.Name + "\x00" + rl.Pattern
				occ := seenRuleKey[k]
				seenRuleKey[k] = occ + 1
				sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%s\x00%d", sub.ID, rl.Name, rl.Pattern, occ)))
				rl.ID = "rr_" + hex.EncodeToString(sum[:8])
			}
			if rl.TimeoutMs <= 0 {
				rl.TimeoutMs = 50
			}
			prepared = append(prepared, rl)
		}
		tx, err := r.st.W.BeginTx(ctx, nil)
		if err != nil {
			r.recordRuleSubFailure(ctx, sub.ID, sub.FailCount, err)
			return RuleSubRefreshResult{}, err
		}
		r.refreshTxCount.Add(1)
		defer func() { _ = tx.Rollback() }()
		stmt, err := tx.PrepareContext(ctx, upsertReplaceRuleSQL)
		if err != nil {
			r.recordRuleSubFailure(ctx, sub.ID, sub.FailCount, err)
			return RuleSubRefreshResult{}, err
		}
		r.refreshPrepareCount.Add(1)
		defer stmt.Close()
		var touched int64
		for _, rl := range prepared {
			res, uerr := stmt.ExecContext(ctx,
				rl.ID, rl.Name, rl.Group, rl.Pattern, rl.Replacement, rl.Scope,
				boolToInt(rl.ScopeTitle), boolToInt(rl.ScopeContent), rl.ExcludeScope,
				boolToInt(rl.IsEnabled), boolToInt(rl.IsRegex), rl.TimeoutMs, rl.Order, now)
			if uerr != nil {
				out.Errors = append(out.Errors, BatchImportError{Index: rl.OrigIndex, Name: rl.Name, Error: uerr.Error()})
			} else {
				out.Imported++
				if ra, _ := res.RowsAffected(); ra == 0 {
					out.Unchanged++
					out.Skipped++
				} else {
					touched += ra
					r.refreshRowsAffected.Add(ra)
				}
			}
		}
		if _, err := tx.ExecContext(ctx, `
UPDATE legado_rule_subs
SET update_ts = ?, etag = ?, body_sha256 = ?, last_error = '', fail_count = 0, next_retry_at = 0, updated_at = ?
WHERE id = ?`, now, finalETag, bodySHA, now, sub.ID); err != nil {
			return RuleSubRefreshResult{}, err
		}
		if err := tx.Commit(); err != nil {
			r.recordRuleSubFailure(ctx, sub.ID, sub.FailCount, err)
			return RuleSubRefreshResult{}, err
		}
		if touched > 0 {
			_ = r.st.CheckpointWALTruncate(ctx)
		}
		out.Failed = len(out.Errors)
	default: // 0: BookSources (pre-tx normalization, dedup keeping last, marshaling, then <=500-row chunk txs)
		list, itemErrs, err := ParseBookSourcesPartial(raw)
		if err != nil {
			r.recordRuleSubFailure(ctx, sub.ID, sub.FailCount, err)
			return RuleSubRefreshResult{}, err
		}
		out.Errors = append(out.Errors, itemErrs...)
		type candEntry struct {
			src     BookSource
			dropped bool
		}
		cands := make([]candEntry, 0, len(list))
		posByURL := make(map[string]int, len(list))
		for _, src := range list {
			src.SubID = sub.ID
			src.IsTrusted = effectiveSub.IsTrusted && r.IsURLTrusted(src.BookSourceURL)
			if !defaultEnabled {
				src.Enabled = false
			}
			if nerr := src.Normalize(); nerr != nil {
				out.Errors = append(out.Errors, BatchImportError{Index: src.OrigIndex, Name: src.BookSourceName, Error: nerr.Error()})
				continue
			}
			if !src.IsSupportedSource() {
				out.Errors = append(out.Errors, BatchImportError{
					Index: src.OrigIndex,
					Name:  src.BookSourceName,
					Error: fmt.Sprintf("legado: unsupported bookSourceType %d (only 0=text, 1=audio, and 3=file are supported)", src.BookSourceType),
				})
				continue
			}
			if feat, ok := SourceRequiresBrowser(src); ok {
				out.Errors = append(out.Errors, BatchImportError{
					Index: src.OrigIndex,
					Name:  src.BookSourceName,
					Error: fmt.Sprintf("legado: source requires a browser/WebView capability (%s)", feat),
				})
				continue
			}
			if prevIdx, exists := posByURL[src.BookSourceURL]; exists {
				cands[prevIdx].dropped = true
				out.Duplicates++
			}
			posByURL[src.BookSourceURL] = len(cands)
			cands = append(cands, candEntry{src: src})
		}

		prepared := make([]preparedSubSourceRow, 0, len(posByURL))
		keptURLs := make(map[string]struct{}, len(posByURL))
		for _, c := range cands {
			if c.dropped {
				continue
			}
			rawBytes, merr := json.Marshal(c.src)
			if merr != nil {
				out.Errors = append(out.Errors, BatchImportError{Index: c.src.OrigIndex, Name: c.src.BookSourceName, Error: merr.Error()})
				continue
			}
			keptURLs[c.src.BookSourceURL] = struct{}{}
			prepared = append(prepared, preparedSubSourceRow{
				src:            c.src,
				rawJSON:        string(rawBytes),
				enabledInt:     boolToInt(c.src.Enabled),
				exploreInt:     boolToInt(c.src.EnabledExplore),
				trustedInt:     boolToInt(c.src.IsTrusted),
				hasLoginInt:    boolToInt(c.src.HasLoginUI()),
				hasLoginURLInt: boolToInt(c.src.HasLoginURL()),
			})
		}

		if len(prepared) == 0 {
			if err := r.applyRuleSubSourceChunk(ctx, sub.ID, nil, true, opts.PruneRemoved, keptURLs, now, finalETag, bodySHA, &out); err != nil {
				r.recordRuleSubFailure(ctx, sub.ID, sub.FailCount, err)
				return out, err
			}
		} else {
			for start := 0; start < len(prepared); start += ruleSubChunkSize {
				end := min(start+ruleSubChunkSize, len(prepared))
				isLast := end == len(prepared)
				if err := r.applyRuleSubSourceChunk(ctx, sub.ID, prepared[start:end], isLast, opts.PruneRemoved, keptURLs, now, finalETag, bodySHA, &out); err != nil {
					r.recordRuleSubFailure(ctx, sub.ID, sub.FailCount, err)
					return out, fmt.Errorf("legado: rule sub %s chunk starting at %d: %w", sub.ID, start/ruleSubChunkSize, err)
				}
			}
		}
		if out.Imported > 0 || out.Updated > 0 || out.Pruned > 0 {
			_ = r.st.CheckpointWALTruncate(ctx)
		}
		out.Failed = len(out.Errors)
	}
	return out, nil
}

func (r *Repo) applyRuleSubSourceChunk(
	ctx context.Context,
	subID string,
	chunk []preparedSubSourceRow,
	isLast bool,
	pruneRemoved bool,
	keptURLs map[string]struct{},
	now int64,
	finalETag string,
	bodySHA string,
	out *RuleSubRefreshResult,
) error {
	var stats struct {
		imported, updated, unchanged, skipped, conflicts, pruned int
		rowsAffected                                             int64
		errors                                                   []BatchImportError
		orphaned                                                 []string
	}
	tx, err := r.st.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	r.refreshTxCount.Add(1)
	defer func() { _ = tx.Rollback() }()

	if len(chunk) > 0 {
		owners, err := querySubChunkOwners(ctx, tx, chunk)
		if err != nil {
			return err
		}
		stmt, err := tx.PrepareContext(ctx, upsertSubSourceSQL)
		if err != nil {
			return err
		}
		r.refreshPrepareCount.Add(1)
		defer stmt.Close()

		var conflictURLs []string
		var nonConflictURLs []string
		for _, item := range chunk {
			existingSub, exists := owners[item.src.BookSourceURL]
			if exists && existingSub != "" && existingSub != subID {
				stats.conflicts++
				stats.skipped++
				conflictURLs = append(conflictURLs, item.src.BookSourceURL)
				continue
			}
			res, uerr := stmt.ExecContext(ctx,
				item.src.SourceID, item.src.BookSourceURL, item.src.BookSourceName,
				item.src.BookSourceGroup, item.src.BookSourceType,
				item.src.CustomOrder, item.enabledInt, item.exploreInt, item.trustedInt,
				item.src.SubID, item.src.SubID, item.hasLoginInt, item.hasLoginURLInt, item.src.Weight,
				item.rawJSON, item.src.RespondTime, item.src.LastUpdateTime, now)
			if uerr != nil {
				stats.errors = append(stats.errors, BatchImportError{Index: item.src.OrigIndex, Name: item.src.BookSourceName, Error: uerr.Error()})
				continue
			}
			nonConflictURLs = append(nonConflictURLs, item.src.BookSourceURL)
			ra, _ := res.RowsAffected()
			if !exists {
				if ra > 0 {
					stats.imported++
					stats.rowsAffected += ra
				}
				owners[item.src.BookSourceURL] = subID
			} else if ra > 0 {
				stats.updated++
				stats.rowsAffected += ra
			} else {
				stats.unchanged++
				stats.skipped++
			}
		}
		if err := recordSubConflictURLs(ctx, tx, subID, conflictURLs); err != nil {
			return err
		}
		if err := clearSubConflictURLsForSub(ctx, tx, subID, nonConflictURLs); err != nil {
			return err
		}
	}

	if isLast {
		if err := pruneStaleSubConflictsForSub(ctx, tx, subID, keptURLs); err != nil {
			return err
		}
		// Sources that disappeared from the feed lose trusted status even
		// though enabled orphans are kept/reported (F-24): trust was granted
		// by feed membership, not permanently.
		if err := downgradeOrphanSubTrust(ctx, tx, subID, keptURLs); err != nil {
			return err
		}
		// Report (never delete) enabled sources that disappeared from the feed.
		orphaned, oerr := listEnabledOrphanIDs(ctx, tx, subID, keptURLs)
		if oerr != nil {
			return oerr
		}
		stats.orphaned = orphaned
		if pruneRemoved {
			pruned, perr := pruneRemovedSubSources(ctx, tx, subID, keptURLs)
			if perr != nil {
				return perr
			}
			if pruned > 0 {
				stats.pruned += pruned
				stats.rowsAffected += int64(pruned)
			}
		}
		if _, err := tx.ExecContext(ctx, `
UPDATE legado_rule_subs
SET update_ts = ?, etag = ?, body_sha256 = ?, last_error = '', fail_count = 0, next_retry_at = 0, updated_at = ?
WHERE id = ?`, now, finalETag, bodySHA, now, subID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("legado: rule sub chunk commit failed: %w", err)
	}
	out.Imported += stats.imported
	out.Updated += stats.updated
	out.Unchanged += stats.unchanged
	out.Conflicts += stats.conflicts
	out.Skipped += stats.skipped
	out.Pruned += stats.pruned
	out.Errors = append(out.Errors, stats.errors...)
	if stats.rowsAffected > 0 {
		r.refreshRowsAffected.Add(stats.rowsAffected)
	}
	if isLast {
		out.OrphanedEnabled = stats.orphaned
		out.OrphanedEnabledCount = len(stats.orphaned)
	}
	return nil
}

func querySubChunkOwners(ctx context.Context, tx *sql.Tx, chunk []preparedSubSourceRow) (map[string]string, error) {
	placeholders := strings.Repeat("?,", len(chunk))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, 0, len(chunk))
	for _, item := range chunk {
		args = append(args, item.src.BookSourceURL)
	}
	rows, err := tx.QueryContext(ctx, `
SELECT ls.book_source_url,
       CASE
         WHEN ls.sub_id = '' AND ls.origin_sub_id = '' THEN '__manual__'
         WHEN ls.sub_id = '' OR rs.id IS NULL THEN ''
         ELSE ls.sub_id
       END AS effective_sub_id
FROM legado_sources ls
LEFT JOIN legado_rule_subs rs ON rs.id = ls.sub_id
WHERE ls.book_source_url IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	owners := make(map[string]string, len(chunk))
	for rows.Next() {
		var u, sid string
		if err := rows.Scan(&u, &sid); err != nil {
			return nil, err
		}
		owners[u] = sid
	}
	return owners, rows.Err()
}

func recordSubConflictURLs(ctx context.Context, tx *sql.Tx, subID string, urls []string) error {
	if len(urls) == 0 {
		return nil
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO legado_rule_sub_conflicts (book_source_url, sub_id) VALUES (?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, u := range urls {
		if _, err := stmt.ExecContext(ctx, u, subID); err != nil {
			return err
		}
	}
	return nil
}

func clearSubConflictURLsForSub(ctx context.Context, tx *sql.Tx, subID string, urls []string) error {
	if len(urls) == 0 {
		return nil
	}
	for start := 0; start < len(urls); start += ruleSubChunkSize {
		batch := urls[start:min(start+ruleSubChunkSize, len(urls))]
		ph := strings.Repeat("?,", len(batch))
		ph = ph[:len(ph)-1]
		args := make([]any, 0, len(batch)+1)
		args = append(args, subID)
		for _, u := range batch {
			args = append(args, u)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM legado_rule_sub_conflicts WHERE sub_id = ? AND book_source_url IN (`+ph+`)`, args...); err != nil {
			return err
		}
	}
	return nil
}

func pruneStaleSubConflictsForSub(ctx context.Context, tx *sql.Tx, subID string, keptURLs map[string]struct{}) error {
	rows, err := tx.QueryContext(ctx, `SELECT book_source_url FROM legado_rule_sub_conflicts WHERE sub_id = ?`, subID)
	if err != nil {
		return err
	}
	var stale []string
	for rows.Next() {
		var u string
		if err := rows.Scan(&u); err != nil {
			_ = rows.Close()
			return err
		}
		if _, keep := keptURLs[u]; !keep {
			stale = append(stale, u)
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return clearSubConflictURLsForSub(ctx, tx, subID, stale)
}

func findSharedConflictURLs(ctx context.Context, tx *sql.Tx, urls []string, excludeSubID string) (map[string]bool, error) {
	shared := make(map[string]bool)
	if len(urls) == 0 {
		return shared, nil
	}
	for start := 0; start < len(urls); start += ruleSubChunkSize {
		batch := urls[start:min(start+ruleSubChunkSize, len(urls))]
		ph := strings.Repeat("?,", len(batch))
		ph = ph[:len(ph)-1]
		args := make([]any, 0, len(batch)+1)
		for _, u := range batch {
			args = append(args, u)
		}
		args = append(args, excludeSubID)
		rows, err := tx.QueryContext(ctx, `
SELECT DISTINCT c.book_source_url
FROM legado_rule_sub_conflicts c
JOIN legado_rule_subs rs ON rs.id = c.sub_id
WHERE c.book_source_url IN (`+ph+`) AND c.sub_id != ?`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var u string
			if err := rows.Scan(&u); err != nil {
				_ = rows.Close()
				return nil, err
			}
			shared[u] = true
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return shared, nil
}

func invalidateSubConflictsForURLs(ctx context.Context, tx *sql.Tx, urls []string, excludeSubID string) error {
	if len(urls) == 0 {
		return nil
	}
	for start := 0; start < len(urls); start += ruleSubChunkSize {
		batch := urls[start:min(start+ruleSubChunkSize, len(urls))]
		ph := strings.Repeat("?,", len(batch))
		ph = ph[:len(ph)-1]
		args := make([]any, 0, len(batch)+1)
		for _, u := range batch {
			args = append(args, u)
		}
		args = append(args, excludeSubID)
		if _, err := tx.ExecContext(ctx, `
UPDATE legado_rule_subs
SET etag = '', body_sha256 = ''
WHERE id IN (
  SELECT sub_id FROM legado_rule_sub_conflicts
  WHERE book_source_url IN (`+ph+`) AND sub_id != ?
)`, args...); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
DELETE FROM legado_rule_sub_conflicts
WHERE book_source_url IN (`+ph+`) AND sub_id != ?`, args...); err != nil {
			return err
		}
	}
	return nil
}

func deleteSourcesAndVarsByID(ctx context.Context, tx *sql.Tx, ids []string) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	totalDeleted := 0
	for start := 0; start < len(ids); start += ruleSubChunkSize {
		batch := ids[start:min(start+ruleSubChunkSize, len(ids))]
		ph := strings.Repeat("?,", len(batch))
		ph = ph[:len(ph)-1]
		args := make([]any, 0, len(batch))
		for _, id := range batch {
			args = append(args, id)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM legado_book_vars WHERE source_id IN (`+ph+`)`, args...); err != nil {
			return 0, err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM legado_sources WHERE source_id IN (`+ph+`)`, args...)
		if err != nil {
			return 0, err
		}
		if ra, _ := res.RowsAffected(); ra > 0 {
			totalDeleted += int(ra)
		}
	}
	return totalDeleted, nil
}

// downgradeOrphanSubTrust clears is_trusted for sub-owned sources absent
// from keptURLs, in bounded chunks.
func downgradeOrphanSubTrust(ctx context.Context, tx *sql.Tx, subID string, keptURLs map[string]struct{}) error {
	rows, err := tx.QueryContext(ctx,
		`SELECT source_id, book_source_url FROM legado_sources WHERE sub_id = ? AND origin_sub_id = ? AND is_trusted = 1`,
		subID, subID)
	if err != nil {
		return err
	}
	var stale []string
	for rows.Next() {
		var id, bookURL string
		if err := rows.Scan(&id, &bookURL); err != nil {
			_ = rows.Close()
			return err
		}
		if _, keep := keptURLs[bookURL]; !keep {
			stale = append(stale, id)
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for start := 0; start < len(stale); start += ruleSubChunkSize {
		batch := stale[start:min(start+ruleSubChunkSize, len(stale))]
		ph := strings.Repeat("?,", len(batch))
		ph = ph[:len(ph)-1]
		args := make([]any, 0, len(batch))
		for _, id := range batch {
			args = append(args, id)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE legado_sources SET is_trusted = 0,
			raw_json = json_set(raw_json, '$.isTrusted', json('false'))
			WHERE source_id IN (`+ph+`)`, args...); err != nil {
			return err
		}
	}
	return nil
}

// listEnabledOrphanIDs returns sources owned by subID that are still enabled but absent from
// keptURLs, excluding URLs also tracked by another subscription (shared sources are never orphans).
func listEnabledOrphanIDs(ctx context.Context, tx *sql.Tx, subID string, keptURLs map[string]struct{}) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT source_id, book_source_url FROM legado_sources WHERE sub_id = ? AND origin_sub_id = ? AND enabled = 1`, subID, subID)
	if err != nil {
		return nil, err
	}
	var ids, urls []string
	for rows.Next() {
		var id, u string
		if err := rows.Scan(&id, &u); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if _, keep := keptURLs[u]; keep {
			continue
		}
		ids = append(ids, id)
		urls = append(urls, u)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	shared, err := findSharedConflictURLs(ctx, tx, urls, subID)
	if err != nil {
		return nil, err
	}
	out := ids[:0]
	for i, id := range ids {
		if !shared[urls[i]] {
			out = append(out, id)
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func pruneRemovedSubSources(ctx context.Context, tx *sql.Tx, subID string, keptURLs map[string]struct{}) (int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT source_id, book_source_url FROM legado_sources WHERE sub_id = ? AND origin_sub_id = ? AND enabled = 0`, subID, subID)
	if err != nil {
		return 0, err
	}
	type staleRow struct {
		id  string
		url string
	}
	var stale []staleRow
	var staleURLs []string
	for rows.Next() {
		var s staleRow
		if err := rows.Scan(&s.id, &s.url); err != nil {
			_ = rows.Close()
			return 0, err
		}
		if _, keep := keptURLs[s.url]; !keep {
			stale = append(stale, s)
			staleURLs = append(staleURLs, s.url)
		}
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(stale) == 0 {
		return 0, nil
	}
	sharedSet, err := findSharedConflictURLs(ctx, tx, staleURLs, subID)
	if err != nil {
		return 0, err
	}
	var deletableIDs, sharedURLs []string
	for _, s := range stale {
		if sharedSet[s.url] {
			sharedURLs = append(sharedURLs, s.url)
		} else {
			deletableIDs = append(deletableIDs, s.id)
		}
	}
	if len(sharedURLs) > 0 {
		for start := 0; start < len(sharedURLs); start += ruleSubChunkSize {
			batch := sharedURLs[start:min(start+ruleSubChunkSize, len(sharedURLs))]
			ph := strings.Repeat("?,", len(batch))
			ph = ph[:len(ph)-1]
			args := make([]any, 0, len(batch)+1)
			args = append(args, subID)
			for _, u := range batch {
				args = append(args, u)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE legado_sources SET sub_id = '' WHERE sub_id = ? AND book_source_url IN (`+ph+`)`, args...); err != nil {
				return 0, err
			}
		}
		if err := invalidateSubConflictsForURLs(ctx, tx, sharedURLs, subID); err != nil {
			return 0, err
		}
	}
	return deleteSourcesAndVarsByID(ctx, tx, deletableIDs)
}

// UpsertReplaceRule saves a Legado ReplaceRule.
func (r *Repo) UpsertReplaceRule(ctx context.Context, rl ReplaceRule) (ReplaceRule, error) {
	return r.upsertReplaceRuleWith(ctx, r.st.W, rl)
}

func (r *Repo) upsertReplaceRuleWith(ctx context.Context, exec sqlExecer, rl ReplaceRule) (ReplaceRule, error) {
	if strings.TrimSpace(rl.Pattern) == "" {
		return ReplaceRule{}, errors.New("replace rule pattern is required")
	}
	if len(rl.Pattern) > maxReplacePatternBytes {
		return ReplaceRule{}, fmt.Errorf("replace rule pattern exceeds %d bytes", maxReplacePatternBytes)
	}
	if len(rl.Replacement) > maxReplaceReplBytes {
		return ReplaceRule{}, fmt.Errorf("replace rule replacement exceeds %d bytes", maxReplaceReplBytes)
	}
	if rl.ID == "" {
		rl.ID = "rr_" + uuid.NewString()[:8]
	}
	if rl.Name == "" {
		rl.Name = rl.Pattern
	}
	if rl.TimeoutMs <= 0 {
		rl.TimeoutMs = 50
	}
	now := time.Now().Unix()
	_, err := exec.ExecContext(ctx, `
INSERT INTO legado_replace_rules (
  id, name, group_name, pattern, replacement, scope, scope_title, scope_content,
  exclude_scope, is_enabled, is_regex, timeout_ms, custom_order, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
  name=excluded.name, group_name=excluded.group_name, pattern=excluded.pattern,
  replacement=excluded.replacement, scope=excluded.scope, scope_title=excluded.scope_title,
  scope_content=excluded.scope_content, exclude_scope=excluded.exclude_scope,
  is_enabled=excluded.is_enabled, is_regex=excluded.is_regex, timeout_ms=excluded.timeout_ms,
  custom_order=excluded.custom_order, updated_at=excluded.updated_at`,
		rl.ID, rl.Name, rl.Group, rl.Pattern, rl.Replacement, rl.Scope,
		boolToInt(rl.ScopeTitle), boolToInt(rl.ScopeContent), rl.ExcludeScope,
		boolToInt(rl.IsEnabled), boolToInt(rl.IsRegex), rl.TimeoutMs, rl.Order, now)
	if err != nil {
		return ReplaceRule{}, err
	}
	return rl, nil
}

// ListReplaceRules returns all ReplaceRules.
func (r *Repo) ListReplaceRules(ctx context.Context, enabledOnly bool) ([]ReplaceRule, error) {
	q := `SELECT id, name, group_name, pattern, replacement, scope, scope_title, scope_content,
	             exclude_scope, is_enabled, is_regex, timeout_ms, custom_order
	      FROM legado_replace_rules`
	if enabledOnly {
		q += ` WHERE is_enabled = 1`
	}
	q += ` ORDER BY custom_order ASC, name ASC`
	rows, err := r.st.R.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReplaceRule
	for rows.Next() {
		var rl ReplaceRule
		var st, sc, en, rx int
		if err := rows.Scan(&rl.ID, &rl.Name, &rl.Group, &rl.Pattern, &rl.Replacement, &rl.Scope,
			&st, &sc, &rl.ExcludeScope, &en, &rx, &rl.TimeoutMs, &rl.Order); err != nil {
			return nil, err
		}
		rl.ScopeTitle = st == 1
		rl.ScopeContent = sc == 1
		rl.IsEnabled = en == 1
		rl.IsRegex = rx == 1
		out = append(out, rl)
	}
	return out, rows.Err()
}

// DeleteReplaceRule removes a ReplaceRule by id.
func (r *Repo) DeleteReplaceRule(ctx context.Context, id string) error {
	_, err := r.st.W.ExecContext(ctx, `DELETE FROM legado_replace_rules WHERE id = ?`, id)
	return err
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
