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

// UpsertSource saves or updates a Legado BookSource while preserving local enabled/order/cookies/variables when merging from a subscription.
func (r *Repo) UpsertSource(ctx context.Context, src BookSource, fromSub bool) (BookSource, error) {
	if err := src.Normalize(); err != nil {
		return BookSource{}, err
	}
	if !src.IsSupportedTextSource() {
		return BookSource{}, fmt.Errorf("legado: unsupported bookSourceType %d (only 0=text and 3=file are supported)", src.BookSourceType)
	}
	if !src.IsTrusted && r.IsURLTrusted(src.BookSourceURL) {
		src.IsTrusted = true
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
		_, err = r.st.W.ExecContext(ctx, `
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
		_, err = r.st.W.ExecContext(ctx, `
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

// ListSources lists stored Legado book sources ordered by custom_order, name.
func (r *Repo) ListSources(ctx context.Context, enabledOnly bool) ([]BookSource, error) {
	q := `SELECT source_id, enabled, enabled_explore, is_trusted, sub_id, custom_order, book_source_group, raw_json FROM legado_sources`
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
		var id, subID, group, raw string
		var enabled, explore, trusted, order int
		if err := rows.Scan(&id, &enabled, &explore, &trusted, &subID, &order, &group, &raw); err != nil {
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
		if group != "" {
			src.BookSourceGroup = group
		}
		out = append(out, src)
	}
	return out, rows.Err()
}

// GetSource retrieves one Legado BookSource by sourceId.
func (r *Repo) GetSource(ctx context.Context, sourceID string) (*BookSource, error) {
	var id, subID, group, raw string
	var enabled, explore, trusted, order int
	err := r.st.R.QueryRowContext(ctx, `
SELECT source_id, enabled, enabled_explore, is_trusted, sub_id, custom_order, book_source_group, raw_json
FROM legado_sources WHERE source_id = ?`, sourceID).Scan(&id, &enabled, &explore, &trusted, &subID, &order, &group, &raw)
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
	if group != "" {
		src.BookSourceGroup = group
	}
	return &src, nil
}

// DeleteSource deletes a Legado BookSource by sourceId.
func (r *Repo) DeleteSource(ctx context.Context, sourceID string) error {
	_, err := r.st.W.ExecContext(ctx, `DELETE FROM legado_sources WHERE source_id = ?`, sourceID)
	return err
}

// UpsertRuleSub saves a RuleSub subscription.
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
	if r.IsURLTrusted(sub.URL) {
		sub.IsTrusted = true
	}
	now := time.Now().Unix()
	_, err := r.st.W.ExecContext(ctx, `
INSERT INTO legado_rule_subs (
  id, name, url, type, custom_order, auto_update, update_ts, update_interval, silent_update,
  js, show_rule, source_url, is_trusted, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(url) DO UPDATE SET
  name=excluded.name, type=excluded.type, custom_order=excluded.custom_order,
  auto_update=excluded.auto_update, update_interval=excluded.update_interval,
  silent_update=excluded.silent_update, js=excluded.js, show_rule=excluded.show_rule,
  source_url=excluded.source_url, is_trusted=excluded.is_trusted, updated_at=excluded.updated_at`,
		sub.ID, sub.Name, sub.URL, sub.Type, sub.CustomOrder, boolToInt(sub.AutoUpdate),
		sub.Update, sub.UpdateInterval, boolToInt(sub.SilentUpdate), sub.JS, sub.ShowRule,
		sub.SourceURL, boolToInt(sub.IsTrusted), now)
	if err != nil {
		return RuleSub{}, err
	}
	return sub, nil
}

// ListRuleSubs returns all configured RuleSub records.
func (r *Repo) ListRuleSubs(ctx context.Context) ([]RuleSub, error) {
	rows, err := r.st.R.QueryContext(ctx, `
SELECT id, name, url, type, custom_order, auto_update, update_ts, update_interval, silent_update,
       js, show_rule, source_url, is_trusted
FROM legado_rule_subs ORDER BY custom_order ASC, name ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RuleSub
	for rows.Next() {
		var s RuleSub
		var autoUp, silentUp, trusted int
		if err := rows.Scan(&s.ID, &s.Name, &s.URL, &s.Type, &s.CustomOrder, &autoUp, &s.Update,
			&s.UpdateInterval, &silentUp, &s.JS, &s.ShowRule, &s.SourceURL, &trusted); err != nil {
			return nil, err
		}
		s.AutoUpdate = autoUp == 1
		s.SilentUpdate = silentUp == 1
		s.IsTrusted = trusted == 1
		out = append(out, s)
	}
	return out, rows.Err()
}

// RefreshRuleSub fetches a RuleSub URL (honoring BOOKROOM_TRUSTED_SOURCE_HOSTS for trusted subs)
// and imports standard Legado BookSource[] (type=0) or ReplaceRule[] (type=3).
func (r *Repo) RefreshRuleSub(ctx context.Context, subID string) (int, error) {
	subs, err := r.ListRuleSubs(ctx)
	if err != nil {
		return 0, err
	}
	var sub *RuleSub
	for i := range subs {
		if subs[i].ID == subID {
			sub = &subs[i]
			break
		}
	}
	if sub == nil {
		return 0, errors.New("rule sub not found")
	}
	eng := NewEngine(r.trustedHosts)
	dummy := &BookSource{BookSourceURL: sub.URL, IsTrusted: sub.IsTrusted && r.IsURLTrusted(sub.URL)}
	raw, _, err := eng.FetchURL(ctx, dummy, sub.URL, 16<<20)
	if err != nil {
		return 0, err
	}
	imported := 0
	switch sub.Type {
	case 3: // ReplaceRules
		rules, err := ParseReplaceRulesJSON(raw)
		if err != nil {
			return 0, err
		}
		for _, rl := range rules {
			if _, err := r.UpsertReplaceRule(ctx, rl); err == nil {
				imported++
			}
		}
	default: // 0: BookSources
		var list []BookSource
		if err := json.Unmarshal(raw, &list); err != nil {
			var single BookSource
			if err2 := json.Unmarshal(raw, &single); err2 != nil {
				return 0, err
			}
			list = []BookSource{single}
		}
		for _, src := range list {
			if !src.IsSupportedTextSource() {
				continue
			}
			src.SubID = sub.ID
			src.IsTrusted = sub.IsTrusted && r.IsURLTrusted(src.BookSourceURL)
			if _, err := r.UpsertSource(ctx, src, true); err == nil {
				imported++
			}
		}
	}
	_, _ = r.st.W.ExecContext(ctx, `UPDATE legado_rule_subs SET update_ts = ?, updated_at = ? WHERE id = ?`, time.Now().Unix(), time.Now().Unix(), sub.ID)
	return imported, nil
}

// UpsertReplaceRule saves a Legado ReplaceRule.
func (r *Repo) UpsertReplaceRule(ctx context.Context, rl ReplaceRule) (ReplaceRule, error) {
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
	_, err := r.st.W.ExecContext(ctx, `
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
