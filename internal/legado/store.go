package legado

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"bookroom/internal/netutil"
	"bookroom/internal/store"
)

// Repo persists Legado book sources, RuleSub subscriptions, and ReplaceRules in BookRoom's SQLite.
type Repo struct {
	st           *store.Store
	trustedHosts []string
}

// NewRepo creates a Repo with optional BOOKROOM_TRUSTED_SOURCE_HOSTS allowlist.
func NewRepo(st *store.Store, trustedHosts []string) *Repo {
	return &Repo{st: st, trustedHosts: trustedHosts}
}

// IsURLTrusted reports whether rawURL's host/host:port matches BOOKROOM_TRUSTED_SOURCE_HOSTS.
func (r *Repo) IsURLTrusted(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return false
	}
	guard := netutil.MustGuard(netutil.Policy{
		AllowTrustedInternal: true,
		TrustedHosts:         r.trustedHosts,
	})
	return guard.IsTrustedURL(u)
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
	if !src.IsSupportedTextSource() {
		return BookSource{}, fmt.Errorf("legado: unsupported bookSourceType %d (only 0=text and 3=file are supported)", src.BookSourceType)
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

	if fromSub {
		_, err = exec.ExecContext(ctx, `
INSERT INTO legado_sources (
  source_id, book_source_url, book_source_name, book_source_group, book_source_type,
  custom_order, enabled, enabled_explore, is_trusted, sub_id, raw_json, respond_time, last_update_time, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(book_source_url) DO UPDATE SET
  book_source_name=excluded.book_source_name,
  book_source_group=CASE WHEN legado_sources.book_source_group='' THEN excluded.book_source_group ELSE legado_sources.book_source_group END,
  book_source_type=excluded.book_source_type,
  is_trusted=excluded.is_trusted,
  sub_id=excluded.sub_id,
  raw_json=excluded.raw_json,
  last_update_time=excluded.last_update_time,
  updated_at=excluded.updated_at`,
			src.SourceID, src.BookSourceURL, src.BookSourceName, src.BookSourceGroup, src.BookSourceType,
			src.CustomOrder, enabledInt, exploreInt, trustedInt, src.SubID, string(rawJSON), src.RespondTime, src.LastUpdateTime, now)
	} else {
		_, err = exec.ExecContext(ctx, `
INSERT INTO legado_sources (
  source_id, book_source_url, book_source_name, book_source_group, book_source_type,
  custom_order, enabled, enabled_explore, is_trusted, sub_id, raw_json, respond_time, last_update_time, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(book_source_url) DO UPDATE SET
  book_source_name=excluded.book_source_name,
  book_source_group=excluded.book_source_group,
  book_source_type=excluded.book_source_type,
  custom_order=excluded.custom_order,
  enabled=excluded.enabled,
  enabled_explore=excluded.enabled_explore,
  is_trusted=excluded.is_trusted,
  raw_json=excluded.raw_json,
  last_update_time=excluded.last_update_time,
  updated_at=excluded.updated_at`,
			src.SourceID, src.BookSourceURL, src.BookSourceName, src.BookSourceGroup, src.BookSourceType,
			src.CustomOrder, enabledInt, exploreInt, trustedInt, src.SubID, string(rawJSON), src.RespondTime, src.LastUpdateTime, now)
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

// PatchSource applies partial fields to an existing source while preserving cookies/variables.
func (r *Repo) PatchSource(ctx context.Context, sourceID string, p SourcePatch) (*BookSource, error) {
	src, err := r.GetSource(ctx, sourceID)
	if err != nil || src == nil {
		return nil, err
	}
	if p.Enabled != nil {
		src.Enabled = *p.Enabled
	}
	if p.EnabledExplore != nil {
		src.EnabledExplore = *p.EnabledExplore
	}
	if p.CustomOrder != nil {
		src.CustomOrder = *p.CustomOrder
	}
	if p.BookSourceGroup != nil {
		src.BookSourceGroup = strings.TrimSpace(*p.BookSourceGroup)
	}
	if p.BookSourceName != nil && strings.TrimSpace(*p.BookSourceName) != "" {
		src.BookSourceName = strings.TrimSpace(*p.BookSourceName)
	}
	saved, err := r.UpsertSource(ctx, *src, false)
	if err != nil {
		return nil, err
	}
	saved.Cookies = src.Cookies
	saved.Variables = src.Variables
	return &saved, nil
}

// UpdateRespondTime records observed response latency in milliseconds for a source.
func (r *Repo) UpdateRespondTime(ctx context.Context, sourceID string, ms int64) error {
	_, err := r.st.W.ExecContext(ctx, `UPDATE legado_sources SET respond_time = ?, updated_at = ? WHERE source_id = ?`, ms, time.Now().Unix(), sourceID)
	return err
}

const bookVarKeyPrefix = "bookVar:"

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
		if k != "" {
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
			if bookURL != "" {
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
			if bookURL != "" {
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
		vars[k] = v
	}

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

// ListSources lists stored Legado book sources ordered by custom_order, name.
func (r *Repo) ListSources(ctx context.Context, enabledOnly bool) ([]BookSource, error) {
	q := `SELECT source_id, enabled, enabled_explore, is_trusted, sub_id, custom_order, book_source_group, respond_time, raw_json, cookies_json, variables_json FROM legado_sources`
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
		var id, subID, group, raw, ckRaw, varRaw string
		var enabled, explore, trusted, order int
		var respondTime int64
		if err := rows.Scan(&id, &enabled, &explore, &trusted, &subID, &order, &group, &respondTime, &raw, &ckRaw, &varRaw); err != nil {
			return nil, err
		}
		var src BookSource
		if err := json.Unmarshal([]byte(raw), &src); err != nil {
			continue
		}
		src.SourceID = id
		src.Enabled = enabled == 1
		src.EnabledExplore = explore == 1
		src.IsTrusted = trusted == 1
		src.SubID = subID
		src.CustomOrder = order
		src.RespondTime = respondTime
		if group != "" {
			src.BookSourceGroup = group
		}
		_ = json.Unmarshal([]byte(ckRaw), &src.Cookies)
		_ = json.Unmarshal([]byte(varRaw), &src.Variables)
		out = append(out, src)
	}
	return out, rows.Err()
}

// GetSource retrieves one Legado BookSource by sourceId (including persisted cookies and variables).
func (r *Repo) GetSource(ctx context.Context, sourceID string) (*BookSource, error) {
	var id, subID, group, raw, ckRaw, varRaw string
	var enabled, explore, trusted, order int
	var respondTime int64
	err := r.st.R.QueryRowContext(ctx, `
SELECT source_id, enabled, enabled_explore, is_trusted, sub_id, custom_order, book_source_group, respond_time, raw_json, cookies_json, variables_json
FROM legado_sources WHERE source_id = ?`, sourceID).Scan(&id, &enabled, &explore, &trusted, &subID, &order, &group, &respondTime, &raw, &ckRaw, &varRaw)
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
	src.Enabled = enabled == 1
	src.EnabledExplore = explore == 1
	src.IsTrusted = trusted == 1
	src.SubID = subID
	src.CustomOrder = order
	src.RespondTime = respondTime
	if group != "" {
		src.BookSourceGroup = group
	}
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

// DeleteSource deletes a Legado BookSource by sourceId (and any persisted per-book variables).
func (r *Repo) DeleteSource(ctx context.Context, sourceID string) error {
	_, _ = r.st.W.ExecContext(ctx, `DELETE FROM legado_book_vars WHERE source_id = ?`, sourceID)
	_, err := r.st.W.ExecContext(ctx, `DELETE FROM legado_sources WHERE source_id = ?`, sourceID)
	return err
}

// BatchImportError reports one invalid item encountered during partial batch import.
type BatchImportError struct {
	Index int    `json:"index"`
	Name  string `json:"name,omitempty"`
	Error string `json:"error"`
}

// RuleSubRefreshResult summarizes a worker-fetched RuleSub refresh.
type RuleSubRefreshResult struct {
	Imported int                `json:"imported"`
	Failed   int                `json:"failed,omitempty"`
	Errors   []BatchImportError `json:"errors,omitempty"`
}

// ParseBookSourcesPartial parses a single BookSource object or JSON array element-by-element
// so one malformed entry does not fail the entire batch.
func ParseBookSourcesPartial(raw []byte) ([]BookSource, []BatchImportError, error) {
	trimmed := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(raw)), "\uFEFF"))
	if trimmed == "" {
		return nil, nil, errors.New("empty Legado BookSource JSON")
	}
	var elems []json.RawMessage
	if strings.HasPrefix(trimmed, "[") {
		if err := json.Unmarshal([]byte(trimmed), &elems); err != nil {
			return nil, nil, fmt.Errorf("invalid Legado BookSource JSON array: %w", err)
		}
	} else if strings.HasPrefix(trimmed, "{") {
		elems = []json.RawMessage{json.RawMessage(trimmed)}
	} else {
		return nil, nil, errors.New("expected Legado BookSource JSON object or array")
	}
	valid := make([]BookSource, 0, len(elems))
	var itemErrs []BatchImportError
	for i, elem := range elems {
		var src BookSource
		if err := json.Unmarshal(elem, &src); err != nil {
			itemErrs = append(itemErrs, BatchImportError{Index: i, Error: err.Error()})
			continue
		}
		if err := src.Normalize(); err != nil {
			itemErrs = append(itemErrs, BatchImportError{Index: i, Name: src.BookSourceName, Error: err.Error()})
			continue
		}
		if !src.IsSupportedTextSource() {
			itemErrs = append(itemErrs, BatchImportError{
				Index: i,
				Name:  src.BookSourceName,
				Error: fmt.Sprintf("unsupported bookSourceType %d (only 0=text and 3=file are supported)", src.BookSourceType),
			})
			continue
		}
		src.OrigIndex = i
		valid = append(valid, src)
	}
	return valid, itemErrs, nil
}

// ParseReplaceRulesPartial parses a ReplaceRule JSON object or array element-by-element.
func ParseReplaceRulesPartial(raw []byte) ([]ReplaceRule, []BatchImportError, error) {
	trimmed := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(raw)), "\uFEFF"))
	if trimmed == "" {
		return nil, nil, errors.New("empty ReplaceRule JSON")
	}
	var elems []json.RawMessage
	if strings.HasPrefix(trimmed, "[") {
		if err := json.Unmarshal([]byte(trimmed), &elems); err != nil {
			return nil, nil, fmt.Errorf("invalid ReplaceRule JSON array: %w", err)
		}
	} else if strings.HasPrefix(trimmed, "{") {
		elems = []json.RawMessage{json.RawMessage(trimmed)}
	} else {
		return nil, nil, errors.New("expected ReplaceRule JSON object or array")
	}
	valid := make([]ReplaceRule, 0, len(elems))
	var itemErrs []BatchImportError
	for i, elem := range elems {
		rules, err := ParseReplaceRulesJSON(elem)
		if err != nil {
			itemErrs = append(itemErrs, BatchImportError{Index: i, Error: err.Error()})
			continue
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
	if sub.Name == "" {
		sub.Name = sub.URL
	}
	if sub.ID == "" {
		sub.ID = "sub_" + uuid.NewString()[:8]
	}
	defaultEnabled := true
	if sub.DefaultEnabled != nil {
		defaultEnabled = *sub.DefaultEnabled
	}
	sub.DefaultEnabled = &defaultEnabled
	sub.IsTrusted = sub.IsTrusted && r.IsURLTrusted(sub.URL)
	now := time.Now().Unix()
	err := r.st.W.QueryRowContext(ctx, `
INSERT INTO legado_rule_subs (
  id, name, url, type, custom_order, auto_update, update_ts, update_interval, silent_update,
  js, show_rule, source_url, is_trusted, default_enabled, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(url) DO UPDATE SET
  name=excluded.name, type=excluded.type, custom_order=excluded.custom_order,
  auto_update=excluded.auto_update, update_interval=excluded.update_interval,
  silent_update=excluded.silent_update, js=excluded.js, show_rule=excluded.show_rule,
  source_url=excluded.source_url, is_trusted=excluded.is_trusted,
  default_enabled=excluded.default_enabled, updated_at=excluded.updated_at
RETURNING id`,
		sub.ID, sub.Name, sub.URL, sub.Type, sub.CustomOrder, boolToInt(sub.AutoUpdate),
		sub.Update, sub.UpdateInterval, boolToInt(sub.SilentUpdate), sub.JS, sub.ShowRule,
		sub.SourceURL, boolToInt(sub.IsTrusted), boolToInt(defaultEnabled), now).Scan(&sub.ID)
	if err != nil {
		return RuleSub{}, err
	}
	return sub, nil
}

// ListRuleSubs returns all configured RuleSub records.
func (r *Repo) ListRuleSubs(ctx context.Context) ([]RuleSub, error) {
	rows, err := r.st.R.QueryContext(ctx, `
SELECT id, name, url, type, custom_order, auto_update, update_ts, update_interval, silent_update,
       js, show_rule, source_url, is_trusted, default_enabled
FROM legado_rule_subs ORDER BY custom_order ASC, name ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RuleSub
	for rows.Next() {
		var s RuleSub
		var autoUp, silentUp, trusted, defEnabled int
		if err := rows.Scan(&s.ID, &s.Name, &s.URL, &s.Type, &s.CustomOrder, &autoUp, &s.Update,
			&s.UpdateInterval, &silentUp, &s.JS, &s.ShowRule, &s.SourceURL, &trusted, &defEnabled); err != nil {
			return nil, err
		}
		s.AutoUpdate = autoUp == 1
		s.SilentUpdate = silentUp == 1
		s.IsTrusted = trusted == 1
		de := defEnabled == 1
		s.DefaultEnabled = &de
		out = append(out, s)
	}
	return out, rows.Err()
}

// DeleteRuleSub deletes a RuleSub subscription by id.
func (r *Repo) DeleteRuleSub(ctx context.Context, id string) error {
	_, err := r.st.W.ExecContext(ctx, `DELETE FROM legado_rule_subs WHERE id = ?`, id)
	return err
}

// RefreshRuleSub fetches and optionally JS-transforms a RuleSub strictly through fetchSub
// (executed inside the isolated legado-worker subprocess — never in the main server process)
// and imports BookSources (type=0) or ReplaceRules (type=3) element-by-element in a single transaction.
func (r *Repo) RefreshRuleSub(ctx context.Context, subID string, fetchSub func(context.Context, RuleSub) ([]byte, error)) (RuleSubRefreshResult, error) {
	if fetchSub == nil {
		return RuleSubRefreshResult{}, errors.New("legado: worker fetcher is required for RuleSub refresh")
	}
	subs, err := r.ListRuleSubs(ctx)
	if err != nil {
		return RuleSubRefreshResult{}, err
	}
	var sub *RuleSub
	for i := range subs {
		if subs[i].ID == subID {
			sub = &subs[i]
			break
		}
	}
	if sub == nil {
		return RuleSubRefreshResult{}, errors.New("rule sub not found")
	}
	effectiveSub := *sub
	effectiveSub.IsTrusted = sub.IsTrusted && r.IsURLTrusted(sub.URL)
	raw, err := fetchSub(ctx, effectiveSub)
	if err != nil {
		return RuleSubRefreshResult{}, err
	}
	defaultEnabled := sub.DefaultEnabled == nil || *sub.DefaultEnabled
	var out RuleSubRefreshResult
	switch sub.Type {
	case 1: // RSS/subscribe sources — validated as JSON and safely skipped (text books only).
		var anyJSON any
		if err := json.Unmarshal(raw, &anyJSON); err != nil {
			return RuleSubRefreshResult{}, err
		}
	case 3: // ReplaceRules (partial element-by-element import inside single batch tx)
		rules, itemErrs, err := ParseReplaceRulesPartial(raw)
		if err != nil {
			return RuleSubRefreshResult{}, err
		}
		out.Errors = append(out.Errors, itemErrs...)
		tx, err := r.st.W.BeginTx(ctx, nil)
		if err != nil {
			return RuleSubRefreshResult{}, err
		}
		defer func() { _ = tx.Rollback() }()
		for _, rl := range rules {
			if _, uerr := r.upsertReplaceRuleWith(ctx, tx, rl); uerr != nil {
				out.Errors = append(out.Errors, BatchImportError{Index: rl.OrigIndex, Name: rl.Name, Error: uerr.Error()})
			} else {
				out.Imported++
			}
		}
		if err := tx.Commit(); err != nil {
			return RuleSubRefreshResult{}, err
		}
		out.Failed = len(out.Errors)
	default: // 0: BookSources (partial element-by-element import inside single batch tx)
		list, itemErrs, err := ParseBookSourcesPartial(raw)
		if err != nil {
			return RuleSubRefreshResult{}, err
		}
		out.Errors = append(out.Errors, itemErrs...)
		tx, err := r.st.W.BeginTx(ctx, nil)
		if err != nil {
			return RuleSubRefreshResult{}, err
		}
		defer func() { _ = tx.Rollback() }()
		for _, src := range list {
			src.SubID = sub.ID
			src.IsTrusted = effectiveSub.IsTrusted && r.IsURLTrusted(src.BookSourceURL)
			if !defaultEnabled {
				src.Enabled = false
			}
			if _, uerr := r.upsertSourceWith(ctx, tx, src, true); uerr != nil {
				out.Errors = append(out.Errors, BatchImportError{Index: src.OrigIndex, Name: src.BookSourceName, Error: uerr.Error()})
			} else {
				out.Imported++
			}
		}
		if err := tx.Commit(); err != nil {
			return RuleSubRefreshResult{}, err
		}
		out.Failed = len(out.Errors)
	}
	_, _ = r.st.W.ExecContext(ctx, `UPDATE legado_rule_subs SET update_ts = ?, updated_at = ? WHERE id = ?`, time.Now().Unix(), time.Now().Unix(), sub.ID)
	return out, nil
}

// UpsertReplaceRule saves a Legado ReplaceRule.
func (r *Repo) UpsertReplaceRule(ctx context.Context, rl ReplaceRule) (ReplaceRule, error) {
	return r.upsertReplaceRuleWith(ctx, r.st.W, rl)
}

func (r *Repo) upsertReplaceRuleWith(ctx context.Context, exec sqlExecer, rl ReplaceRule) (ReplaceRule, error) {
	if strings.TrimSpace(rl.Pattern) == "" {
		return ReplaceRule{}, errors.New("replace rule pattern is required")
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
