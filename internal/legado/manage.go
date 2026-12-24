// Ported group-token, sort/filter, batch-management and import-preview semantics from
// 阅读Sigma (legado-E): BookSource.kt, BookSourceSort.kt, BookSourceViewModel.kt,
// ImportBookSourceViewModel.kt, ReplaceRuleViewModel.kt
// (https://github.com/Luoyacheng/legado-E, GPL-3.0).
package legado

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"bookroom/internal/legado/domain"
)

// SourceRequiresBrowser reports whether src depends on a WebView / browser-only capability.
func SourceRequiresBrowser(src BookSource) (string, bool) {
	raw, err := json.Marshal(src)
	if err != nil {
		return "", false
	}
	return domain.DetectBrowserFeatureInSourceJSON(raw)
}

// SplitGroupTokens splits a Legado group string on comma/semicolon (ASCII & CJK), matching
// Legado AppPattern.splitGroupRegex, trimming blanks and deduplicating while keeping order.
func SplitGroupTokens(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == '，' || r == '；'
	})
	out := make([]string, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, p := range parts {
		tok := strings.TrimSpace(p)
		if tok == "" {
			continue
		}
		if _, dup := seen[tok]; dup {
			continue
		}
		seen[tok] = struct{}{}
		out = append(out, tok)
	}
	return out
}

// JoinGroupTokens joins group tokens back into Legado's canonical comma-separated form.
func JoinGroupTokens(tokens []string) string {
	return strings.Join(tokens, ",")
}

// HasGroupToken reports whether raw contains target as an exact split group token.
func HasGroupToken(raw, target string) bool {
	target = strings.TrimSpace(target)
	if target == "" {
		return false
	}
	for _, tok := range SplitGroupTokens(raw) {
		if tok == target {
			return true
		}
	}
	return false
}

// HasGroupTokenFold reports whether raw contains target as a case-insensitive split group token.
func HasGroupTokenFold(raw, target string) bool {
	target = strings.TrimSpace(target)
	if target == "" {
		return false
	}
	for _, tok := range SplitGroupTokens(raw) {
		if strings.EqualFold(tok, target) {
			return true
		}
	}
	return false
}

// AddGroupTokens appends any tokens in add (split on [,;，；]) that are not already present.
func AddGroupTokens(raw, add string) string {
	tokens := SplitGroupTokens(raw)
	seen := make(map[string]struct{}, len(tokens))
	for _, t := range tokens {
		seen[t] = struct{}{}
	}
	for _, t := range SplitGroupTokens(add) {
		if _, exists := seen[t]; !exists {
			seen[t] = struct{}{}
			tokens = append(tokens, t)
		}
	}
	return JoinGroupTokens(tokens)
}

// RemoveGroupTokens removes every token in rem (split on [,;，；]) from raw.
func RemoveGroupTokens(raw, rem string) string {
	drop := make(map[string]struct{})
	for _, t := range SplitGroupTokens(rem) {
		drop[t] = struct{}{}
	}
	if len(drop) == 0 {
		return raw
	}
	tokens := SplitGroupTokens(raw)
	kept := make([]string, 0, len(tokens))
	for _, t := range tokens {
		if _, rm := drop[t]; !rm {
			kept = append(kept, t)
		}
	}
	return JoinGroupTokens(kept)
}

// RenameGroupToken replaces exact token from with to (deduplicating if to is already present).
func RenameGroupToken(raw, from, to string) (string, bool) {
	from = strings.TrimSpace(from)
	to = strings.TrimSpace(to)
	if from == "" || to == "" || from == to {
		return raw, false
	}
	tokens := SplitGroupTokens(raw)
	changed := false
	seen := make(map[string]struct{}, len(tokens))
	out := make([]string, 0, len(tokens))
	for _, t := range tokens {
		if t == from {
			changed = true
			for _, nt := range SplitGroupTokens(to) {
				if _, dup := seen[nt]; !dup {
					seen[nt] = struct{}{}
					out = append(out, nt)
				}
			}
			continue
		}
		if _, dup := seen[t]; !dup {
			seen[t] = struct{}{}
			out = append(out, t)
		}
	}
	if !changed {
		return raw, false
	}
	return JoinGroupTokens(out), true
}

// IsInvalidGroupToken matches Legado BookSource.removeInvalidGroups(): tokens containing "失效",
// check timeout/empty-rule markers, or fixed check-exception markers (BR-XST-006).
func IsInvalidGroupToken(tok string) bool {
	return strings.Contains(tok, "失效") ||
		tok == "校验超时" ||
		tok == "搜索链接规则为空" ||
		tok == "发现规则为空" ||
		tok == "搜索检查异常" ||
		tok == "发现检查异常"
}

// RemoveInvalidGroupTokens strips all Legado check-failure markers from raw.
func RemoveInvalidGroupTokens(raw string) string {
	tokens := SplitGroupTokens(raw)
	kept := make([]string, 0, len(tokens))
	for _, t := range tokens {
		if !IsInvalidGroupToken(t) {
			kept = append(kept, t)
		}
	}
	return JoinGroupTokens(kept)
}

// InvalidGroupTokens returns the Legado check-failure markers currently carried in raw.
func InvalidGroupTokens(raw string) []string {
	tokens := SplitGroupTokens(raw)
	out := make([]string, 0)
	for _, t := range tokens {
		if IsInvalidGroupToken(t) {
			out = append(out, t)
		}
	}
	return out
}

// sourceGroupTokenCond matches rows whose comma/semicolon-separated book_source_group contains
// an exact trimmed group token, using a LIKE pre-filter before the recursive token split.
const sourceGroupTokenCond = `(book_source_group LIKE ? ESCAPE '\' AND EXISTS (
  WITH RECURSIVE _grp(tok, rest) AS (
    SELECT '', REPLACE(REPLACE(REPLACE(legado_sources.book_source_group, '，', ','), ';', ','), '；', ',') || ','
    UNION ALL
    SELECT TRIM(SUBSTR(rest, 1, INSTR(rest, ',') - 1)), SUBSTR(rest, INSTR(rest, ',') + 1)
    FROM _grp WHERE rest != ''
  )
  SELECT 1 FROM _grp WHERE tok = ?
))`

var sourceListFilterConds = map[string]string{
	"enabled":         "enabled = 1",
	"disabled":        "enabled = 0",
	"needLogin":       "(has_login_ui = 1 OR has_login_url = 1)",
	"noGroup":         "TRIM(book_source_group) = ''",
	"enabledExplore":  "enabled_explore = 1",
	"disabledExplore": "enabled_explore = 0",
}

func sourceSummaryOrderBy(sortKey string, desc bool) (string, error) {
	switch sortKey {
	case "", "enabled":
		if desc {
			return "enabled ASC, custom_order DESC, book_source_name DESC", nil
		}
		return "enabled DESC, custom_order ASC, book_source_name ASC", nil
	case "manual":
		if desc {
			return "custom_order DESC, book_source_name DESC", nil
		}
		return "custom_order ASC, book_source_name ASC", nil
	case "smart":
		// Legado smart sort orders by weight descending by default; desc reverses it.
		if desc {
			return "weight ASC, custom_order DESC, book_source_name DESC", nil
		}
		return "weight DESC, custom_order ASC, book_source_name ASC", nil
	case "name":
		if desc {
			return "book_source_name COLLATE NOCASE DESC, source_id DESC", nil
		}
		return "book_source_name COLLATE NOCASE ASC, source_id ASC", nil
	case "url":
		if desc {
			return "book_source_url COLLATE NOCASE DESC, source_id DESC", nil
		}
		return "book_source_url COLLATE NOCASE ASC, source_id ASC", nil
	case "respondTime":
		if desc {
			return "respond_time DESC, book_source_name DESC", nil
		}
		return "respond_time ASC, book_source_name ASC", nil
	case "updateTime":
		if desc {
			return "last_update_time ASC, book_source_name ASC", nil
		}
		return "last_update_time DESC, book_source_name ASC", nil
	default:
		return "", fmt.Errorf("legado: unknown source sort %q", sortKey)
	}
}

// GroupCount represents a distinct group token and how many sources or rules carry it.
type GroupCount struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

const sqlInChunkSize = 500

// ListSourcesByIDs returns full BookSources matching ids, preserving the requested ID order
// (ignoring missing IDs and deduplicating). Queries are chunked below SQLite's variable cap (S6-13).
func (r *Repo) ListSourcesByIDs(ctx context.Context, ids []string) ([]BookSource, error) {
	clean := dedupStrings(ids)
	if len(clean) == 0 {
		return []BookSource{}, nil
	}
	byID := make(map[string]BookSource, len(clean))
	for start := 0; start < len(clean); start += sqlInChunkSize {
		chunk := clean[start:min(start+sqlInChunkSize, len(clean))]
		placeholders := strings.Repeat("?,", len(chunk))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		rows, err := r.st.R.QueryContext(ctx,
			`SELECT `+sourceRowColumns+` FROM legado_sources WHERE source_id IN (`+placeholders+`)`,
			args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			src, ok, err := scanSourceRow(rows)
			if err != nil {
				_ = rows.Close()
				return nil, err
			}
			if ok {
				byID[src.SourceID] = src
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	out := make([]BookSource, 0, len(byID))
	for _, id := range clean {
		if src, ok := byID[id]; ok {
			out = append(out, src)
		}
	}
	return out, nil
}

// ListSourceGroups returns all distinct group tokens across legado_sources sorted by name.
func (r *Repo) ListSourceGroups(ctx context.Context) ([]GroupCount, error) {
	rows, err := r.st.R.QueryContext(ctx, `SELECT book_source_group FROM legado_sources WHERE TRIM(book_source_group) != ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return countGroupsFromRows(rows)
}

// ListReplaceRuleGroups returns all distinct group tokens across legado_replace_rules sorted by name.
func (r *Repo) ListReplaceRuleGroups(ctx context.Context) ([]GroupCount, error) {
	rows, err := r.st.R.QueryContext(ctx, `SELECT group_name FROM legado_replace_rules WHERE TRIM(group_name) != ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return countGroupsFromRows(rows)
}

func countGroupsFromRows(rows *sql.Rows) ([]GroupCount, error) {
	counts := make(map[string]int)
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		for _, tok := range SplitGroupTokens(raw) {
			counts[tok]++
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]GroupCount, 0, len(counts))
	for name, cnt := range counts {
		out = append(out, GroupCount{Name: name, Count: cnt})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// RenameSourceGroup renames exact group token from -> to across every matching source.
func (r *Repo) RenameSourceGroup(ctx context.Context, from, to string) (int, error) {
	return r.rewriteGroups(ctx, "legado_sources", "source_id", "book_source_group", func(raw string) (string, bool) {
		return RenameGroupToken(raw, from, to)
	})
}

// RemoveSourceGroup removes exact group token name from every source that carries it.
func (r *Repo) RemoveSourceGroup(ctx context.Context, name string) (int, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return 0, errors.New("group name is required")
	}
	return r.rewriteGroups(ctx, "legado_sources", "source_id", "book_source_group", func(raw string) (string, bool) {
		if !HasGroupToken(raw, name) {
			return raw, false
		}
		return RemoveGroupTokens(raw, name), true
	})
}

// RenameReplaceRuleGroup renames exact group token from -> to across every matching replace rule.
func (r *Repo) RenameReplaceRuleGroup(ctx context.Context, from, to string) (int, error) {
	return r.rewriteGroups(ctx, "legado_replace_rules", "id", "group_name", func(raw string) (string, bool) {
		return RenameGroupToken(raw, from, to)
	})
}

// RemoveReplaceRuleGroup removes exact group token name from every replace rule that carries it.
func (r *Repo) RemoveReplaceRuleGroup(ctx context.Context, name string) (int, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return 0, errors.New("group name is required")
	}
	return r.rewriteGroups(ctx, "legado_replace_rules", "id", "group_name", func(raw string) (string, bool) {
		if !HasGroupToken(raw, name) {
			return raw, false
		}
		return RemoveGroupTokens(raw, name), true
	})
}

func (r *Repo) rewriteGroups(ctx context.Context, table, idCol, grpCol string, fn func(string) (string, bool)) (int, error) {
	tx, err := r.st.W.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, fmt.Sprintf(`SELECT %s, %s FROM %s WHERE TRIM(%s) != ''`, idCol, grpCol, table, grpCol))
	if err != nil {
		return 0, err
	}
	type upd struct {
		id  string
		grp string
	}
	var updates []upd
	for rows.Next() {
		var id, grp string
		if err := rows.Scan(&id, &grp); err != nil {
			_ = rows.Close()
			return 0, err
		}
		if next, changed := fn(grp); changed {
			updates = append(updates, upd{id: id, grp: next})
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}

	now := time.Now().Unix()
	stmt, err := tx.PrepareContext(ctx, fmt.Sprintf(`UPDATE %s SET %s = ?, updated_at = ? WHERE %s = ?`, table, grpCol, idCol))
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	for _, u := range updates {
		if _, err := stmt.ExecContext(ctx, u.grp, now, u.id); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return len(updates), nil
}

// BatchSources applies one Legado selection action atomically to the given source IDs.
func (r *Repo) BatchSources(ctx context.Context, ids []string, action, group string) (int, error) {
	clean := dedupStrings(ids)
	if len(clean) == 0 {
		return 0, errors.New("ids must not be empty")
	}
	tx, err := r.st.W.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().Unix()
	var affected int

	switch action {
	case "enable", "disable", "enableExplore", "disableExplore":
		col, val := "enabled", 1
		switch action {
		case "disable":
			val = 0
		case "enableExplore":
			col, val = "enabled_explore", 1
		case "disableExplore":
			col, val = "enabled_explore", 0
		}
		stmt, err := tx.PrepareContext(ctx, fmt.Sprintf(`UPDATE legado_sources SET %s = ?, updated_at = ? WHERE source_id = ?`, col))
		if err != nil {
			return 0, err
		}
		defer stmt.Close()
		for _, id := range clean {
			res, err := stmt.ExecContext(ctx, val, now, id)
			if err != nil {
				return 0, err
			}
			if ra, _ := res.RowsAffected(); ra > 0 {
				affected++
			}
		}
	case "toTop", "toBottom":
		var edge int
		if action == "toTop" {
			_ = tx.QueryRowContext(ctx, `SELECT COALESCE(MIN(custom_order), 0) FROM legado_sources`).Scan(&edge)
		} else {
			_ = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(custom_order), 0) FROM legado_sources`).Scan(&edge)
		}
		stmt, err := tx.PrepareContext(ctx, `UPDATE legado_sources SET custom_order = ?, updated_at = ? WHERE source_id = ?`)
		if err != nil {
			return 0, err
		}
		defer stmt.Close()
		for i, id := range clean {
			var ord int
			if action == "toTop" {
				ord = edge - len(clean) + i
			} else {
				ord = edge + 1 + i
			}
			res, err := stmt.ExecContext(ctx, ord, now, id)
			if err != nil {
				return 0, err
			}
			if ra, _ := res.RowsAffected(); ra > 0 {
				affected++
			}
		}
	case "addGroup", "removeGroup":
		group = strings.TrimSpace(group)
		if group == "" {
			return 0, errors.New("group is required for addGroup/removeGroup")
		}
		selStmt, err := tx.PrepareContext(ctx, `SELECT book_source_group FROM legado_sources WHERE source_id = ?`)
		if err != nil {
			return 0, err
		}
		defer selStmt.Close()
		updStmt, err := tx.PrepareContext(ctx, `UPDATE legado_sources SET book_source_group = ?, updated_at = ? WHERE source_id = ?`)
		if err != nil {
			return 0, err
		}
		defer updStmt.Close()
		for _, id := range clean {
			var cur string
			if err := selStmt.QueryRowContext(ctx, id).Scan(&cur); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				return 0, err
			}
			var next string
			if action == "addGroup" {
				next = AddGroupTokens(cur, group)
			} else {
				next = RemoveGroupTokens(cur, group)
			}
			if next == cur {
				continue
			}
			res, err := updStmt.ExecContext(ctx, next, now, id)
			if err != nil {
				return 0, err
			}
			if ra, _ := res.RowsAffected(); ra > 0 {
				affected++
			}
		}
	case "clearInvalidGroups":
		selStmt, err := tx.PrepareContext(ctx, `SELECT book_source_group FROM legado_sources WHERE source_id = ?`)
		if err != nil {
			return 0, err
		}
		defer selStmt.Close()
		updStmt, err := tx.PrepareContext(ctx, `UPDATE legado_sources SET book_source_group = ?, updated_at = ? WHERE source_id = ?`)
		if err != nil {
			return 0, err
		}
		defer updStmt.Close()
		for _, id := range clean {
			var cur string
			if err := selStmt.QueryRowContext(ctx, id).Scan(&cur); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				return 0, err
			}
			next := RemoveInvalidGroupTokens(cur)
			if next == cur {
				continue
			}
			res, err := updStmt.ExecContext(ctx, next, now, id)
			if err != nil {
				return 0, err
			}
			if ra, _ := res.RowsAffected(); ra > 0 {
				affected++
			}
		}
	case "delete":
		n, err := deleteSourcesAndVarsByID(ctx, tx, clean)
		if err != nil {
			return 0, err
		}
		affected = n
	default:
		return 0, fmt.Errorf("legado: unknown batch action %q", action)
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return affected, nil
}

// UpdateSourceCheckResult persists a source's updated group markers and response time after a
// check run without touching its comment or raw rule JSON.
func (r *Repo) UpdateSourceCheckResult(ctx context.Context, sourceID, newGroup string, respondTime int64) error {
	_, err := r.st.W.ExecContext(ctx,
		`UPDATE legado_sources SET book_source_group = ?, respond_time = ?, updated_at = ? WHERE source_id = ?`,
		newGroup, respondTime, time.Now().Unix(), sourceID)
	return err
}

// SourceCheckUpdate is one source's updated check result for batch persistence.
type SourceCheckUpdate struct {
	SourceID    string
	Group       string
	RespondTime int64
}

// UpdateSourceCheckResults batch-updates check results inside a single BEGIN IMMEDIATE
// write transaction (the write pool is configured with _txlock=immediate).
func (r *Repo) UpdateSourceCheckResults(ctx context.Context, updates []SourceCheckUpdate) error {
	if len(updates) == 0 {
		return nil
	}
	tx, err := r.st.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx,
		`UPDATE legado_sources SET book_source_group = ?, respond_time = ?, updated_at = ? WHERE source_id = ?`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	now := time.Now().Unix()
	for _, update := range updates {
		if strings.TrimSpace(update.SourceID) == "" {
			continue
		}
		if _, err := stmt.ExecContext(ctx, update.Group, update.RespondTime, now, update.SourceID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ListReplaceRulesByIDs returns ReplaceRules matching ids in the requested order.
// Queries are chunked below SQLite's variable cap (S6-13).
func (r *Repo) ListReplaceRulesByIDs(ctx context.Context, ids []string) ([]ReplaceRule, error) {
	clean := dedupStrings(ids)
	if len(clean) == 0 {
		return []ReplaceRule{}, nil
	}
	byID := make(map[string]ReplaceRule, len(clean))
	for start := 0; start < len(clean); start += sqlInChunkSize {
		chunk := clean[start:min(start+sqlInChunkSize, len(clean))]
		placeholders := strings.Repeat("?,", len(chunk))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		rows, err := r.st.R.QueryContext(ctx,
			`SELECT id, name, group_name, pattern, replacement, scope, scope_title, scope_content,
			        exclude_scope, is_enabled, is_regex, timeout_ms, custom_order
			 FROM legado_replace_rules WHERE id IN (`+placeholders+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var rl ReplaceRule
			var st, sc, en, rx int
			if err := rows.Scan(&rl.ID, &rl.Name, &rl.Group, &rl.Pattern, &rl.Replacement, &rl.Scope,
				&st, &sc, &rl.ExcludeScope, &en, &rx, &rl.TimeoutMs, &rl.Order); err != nil {
				_ = rows.Close()
				return nil, err
			}
			rl.ScopeTitle = st == 1
			rl.ScopeContent = sc == 1
			rl.IsEnabled = en == 1
			rl.IsRegex = rx == 1
			byID[rl.ID] = rl
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	out := make([]ReplaceRule, 0, len(byID))
	for _, id := range clean {
		if rl, ok := byID[id]; ok {
			out = append(out, rl)
		}
	}
	return out, nil
}

// BatchReplaceRules applies one Legado selection action atomically to the given ReplaceRule IDs.
func (r *Repo) BatchReplaceRules(ctx context.Context, ids []string, action, group string) (int, error) {
	clean := dedupStrings(ids)
	if len(clean) == 0 {
		return 0, errors.New("ids must not be empty")
	}
	tx, err := r.st.W.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().Unix()
	var affected int

	switch action {
	case "enable", "disable":
		val := 1
		if action == "disable" {
			val = 0
		}
		stmt, err := tx.PrepareContext(ctx, `UPDATE legado_replace_rules SET is_enabled = ?, updated_at = ? WHERE id = ?`)
		if err != nil {
			return 0, err
		}
		defer stmt.Close()
		for _, id := range clean {
			res, err := stmt.ExecContext(ctx, val, now, id)
			if err != nil {
				return 0, err
			}
			if ra, _ := res.RowsAffected(); ra > 0 {
				affected++
			}
		}
	case "toTop", "toBottom":
		var edge int
		if action == "toTop" {
			_ = tx.QueryRowContext(ctx, `SELECT COALESCE(MIN(custom_order), 0) FROM legado_replace_rules`).Scan(&edge)
		} else {
			_ = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(custom_order), 0) FROM legado_replace_rules`).Scan(&edge)
		}
		stmt, err := tx.PrepareContext(ctx, `UPDATE legado_replace_rules SET custom_order = ?, updated_at = ? WHERE id = ?`)
		if err != nil {
			return 0, err
		}
		defer stmt.Close()
		for i, id := range clean {
			var ord int
			if action == "toTop" {
				ord = edge - len(clean) + i
			} else {
				ord = edge + 1 + i
			}
			res, err := stmt.ExecContext(ctx, ord, now, id)
			if err != nil {
				return 0, err
			}
			if ra, _ := res.RowsAffected(); ra > 0 {
				affected++
			}
		}
	case "addGroup", "removeGroup":
		group = strings.TrimSpace(group)
		if group == "" {
			return 0, errors.New("group is required for addGroup/removeGroup")
		}
		selStmt, err := tx.PrepareContext(ctx, `SELECT group_name FROM legado_replace_rules WHERE id = ?`)
		if err != nil {
			return 0, err
		}
		defer selStmt.Close()
		updStmt, err := tx.PrepareContext(ctx, `UPDATE legado_replace_rules SET group_name = ?, updated_at = ? WHERE id = ?`)
		if err != nil {
			return 0, err
		}
		defer updStmt.Close()
		for _, id := range clean {
			var cur string
			if err := selStmt.QueryRowContext(ctx, id).Scan(&cur); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				return 0, err
			}
			var next string
			if action == "addGroup" {
				next = AddGroupTokens(cur, group)
			} else {
				next = RemoveGroupTokens(cur, group)
			}
			if next == cur {
				continue
			}
			res, err := updStmt.ExecContext(ctx, next, now, id)
			if err != nil {
				return 0, err
			}
			if ra, _ := res.RowsAffected(); ra > 0 {
				affected++
			}
		}
	case "delete":
		stmt, err := tx.PrepareContext(ctx, `DELETE FROM legado_replace_rules WHERE id = ?`)
		if err != nil {
			return 0, err
		}
		defer stmt.Close()
		for _, id := range clean {
			res, err := stmt.ExecContext(ctx, id)
			if err != nil {
				return 0, err
			}
			if ra, _ := res.RowsAffected(); ra > 0 {
				affected++
			}
		}
	default:
		return 0, fmt.Errorf("legado: unknown replace rule batch action %q", action)
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return affected, nil
}

// SkippedImport describes one entry automatically excluded during import preview.
type SkippedImport struct {
	Index  int    `json:"index"`
	Name   string `json:"name,omitempty"`
	Reason string `json:"reason"` // unsupportedType | requiresBrowser | invalid
	Detail string `json:"detail,omitempty"`
}

// SourceImportPreviewItem represents one importable book source classified against stored sources.
type SourceImportPreviewItem struct {
	Index  int        `json:"index"`
	Status string     `json:"status"` // new | update | existing
	Source BookSource `json:"source"`
}

// SourceImportPreview holds the full dry-run import preview response.
type SourceImportPreview struct {
	Items   []SourceImportPreviewItem `json:"items"`
	Skipped []SkippedImport           `json:"skipped"`
}

// PreviewSourceImport parses a Legado JSON object or array and classifies each entry as
// new/update/existing without writing to SQLite, filtering out unsupported types and
// browser-dependent sources into Skipped.
func (r *Repo) PreviewSourceImport(ctx context.Context, raw []byte) (SourceImportPreview, error) {
	trimmed := trimBOMJSONBytes(raw)
	if len(trimmed) == 0 {
		return SourceImportPreview{}, errors.New("empty Legado BookSource JSON")
	}

	var parsed []BookSource
	skipped := make([]SkippedImport, 0)
	parseOne := func(idx int, elem []byte) {
		var src BookSource
		if err := json.Unmarshal(elem, &src); err != nil {
			skipped = append(skipped, SkippedImport{Index: idx, Reason: "invalid", Detail: err.Error()})
			return
		}
		if err := src.Normalize(); err != nil {
			skipped = append(skipped, SkippedImport{Index: idx, Name: src.BookSourceName, Reason: "invalid", Detail: err.Error()})
			return
		}
		if !src.IsSupportedSource() {
			skipped = append(skipped, SkippedImport{
				Index:  idx,
				Name:   src.BookSourceName,
				Reason: "unsupportedType",
				Detail: fmt.Sprintf("type %d", src.BookSourceType),
			})
			return
		}
		if feat, ok := domain.DetectBrowserFeatureInSourceJSON(elem); ok {
			skipped = append(skipped, SkippedImport{
				Index:  idx,
				Name:   src.BookSourceName,
				Reason: "requiresBrowser",
				Detail: feat,
			})
			return
		}
		src.OrigIndex = idx
		parsed = append(parsed, src)
	}

	switch trimmed[0] {
	case '[':
		if err := streamJSONArrayElements(trimmed, "invalid Legado BookSource JSON array", func(idx int, elem json.RawMessage) {
			parseOne(idx, elem)
		}); err != nil {
			return SourceImportPreview{}, err
		}
	case '{':
		parseOne(0, trimmed)
	default:
		return SourceImportPreview{}, errors.New("expected Legado BookSource JSON object or array")
	}

	// Deduplicate by bookSourceUrl keeping the last entry (Legado import semantics).
	type cand struct {
		src     BookSource
		dropped bool
	}
	cands := make([]cand, 0, len(parsed))
	posByURL := make(map[string]int, len(parsed))
	for _, s := range parsed {
		if prev, exists := posByURL[s.BookSourceURL]; exists {
			cands[prev].dropped = true
		}
		posByURL[s.BookSourceURL] = len(cands)
		cands = append(cands, cand{src: s})
	}

	urls := make([]string, 0, len(posByURL))
	for u := range posByURL {
		urls = append(urls, u)
	}
	existing, err := r.loadStoredSourceSnapshotsByURL(ctx, urls)
	if err != nil {
		return SourceImportPreview{}, err
	}

	items := make([]SourceImportPreviewItem, 0, len(posByURL))
	for _, c := range cands {
		if c.dropped {
			continue
		}
		status := "new"
		if stored, ok := existing[c.src.BookSourceURL]; ok {
			if storedSourceMatchesImport(stored, c.src) {
				status = "existing"
			} else {
				status = "update"
			}
		}
		items = append(items, SourceImportPreviewItem{
			Index:  c.src.OrigIndex,
			Status: status,
			Source: c.src,
		})
	}
	return SourceImportPreview{Items: items, Skipped: skipped}, nil
}

type storedSourceSnapshot struct {
	BookSourceName  string
	BookSourceGroup string
	CustomOrder     int
	Enabled         bool
	EnabledExplore  bool
	LastUpdateTime  int64
	RawJSON         string
}

func (r *Repo) loadStoredSourceSnapshotsByURL(ctx context.Context, urls []string) (map[string]storedSourceSnapshot, error) {
	out := make(map[string]storedSourceSnapshot, len(urls))
	if len(urls) == 0 {
		return out, nil
	}
	const chunkSize = 400
	for start := 0; start < len(urls); start += chunkSize {
		end := min(start+chunkSize, len(urls))
		chunk := urls[start:end]
		ph := strings.Repeat("?,", len(chunk))
		ph = ph[:len(ph)-1]
		args := make([]any, len(chunk))
		for i, u := range chunk {
			args[i] = u
		}
		rows, err := r.st.R.QueryContext(ctx,
			`SELECT book_source_url, book_source_name, book_source_group, custom_order, enabled, enabled_explore, last_update_time, raw_json
			 FROM legado_sources WHERE book_source_url IN (`+ph+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var u string
			var s storedSourceSnapshot
			var en, ex int
			if err := rows.Scan(&u, &s.BookSourceName, &s.BookSourceGroup, &s.CustomOrder, &en, &ex, &s.LastUpdateTime, &s.RawJSON); err != nil {
				_ = rows.Close()
				return nil, err
			}
			s.Enabled = en == 1
			s.EnabledExplore = ex == 1
			out[u] = s
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	return out, nil
}

func storedSourceMatchesImport(stored storedSourceSnapshot, incoming BookSource) bool {
	if incoming.LastUpdateTime > 0 && stored.LastUpdateTime > 0 && incoming.LastUpdateTime > stored.LastUpdateTime {
		return false
	}
	var prev BookSource
	if json.Unmarshal([]byte(stored.RawJSON), &prev) != nil {
		return false
	}
	// Compare meaningful rule/metadata equality ignoring runtime-only fields.
	norm := func(s BookSource) string {
		s.SourceID = ""
		s.CustomOrder = 0
		s.RespondTime = 0
		s.IsTrusted = false
		s.SubID = ""
		s.Cookies = nil
		s.Variables = nil
		b, _ := json.Marshal(s)
		return string(b)
	}
	prev.BookSourceName = stored.BookSourceName
	prev.BookSourceGroup = stored.BookSourceGroup
	prev.Enabled = stored.Enabled
	prev.EnabledExplore = stored.EnabledExplore
	if incoming.LastUpdateTime == 0 {
		prev.LastUpdateTime = 0
	}
	return norm(prev) == norm(incoming)
}

// SourceImportCommitOptions mirrors Legado ImportBookSourceViewModel.importSelect options.
type SourceImportCommitOptions struct {
	Sources     []BookSource
	CustomGroup string
	AppendGroup bool
	KeepName    bool
	KeepGroup   bool
	KeepEnabled bool
}

// CommitSourceImport imports previewed book sources atomically, re-checking unsupported/browser
// filters, enforcing IsTrusted=false for manual imports, preserving stored customOrder, and
// applying Legado keep* + customGroup options.
func (r *Repo) CommitSourceImport(ctx context.Context, opts SourceImportCommitOptions) ([]BookSource, []BatchImportError, error) {
	if len(opts.Sources) == 0 {
		return nil, nil, errors.New("sources must not be empty")
	}
	urls := make([]string, 0, len(opts.Sources))
	for _, s := range opts.Sources {
		if u := strings.TrimSpace(s.BookSourceURL); u != "" {
			urls = append(urls, u)
		}
	}
	existing, err := r.loadStoredSourceSnapshotsByURL(ctx, dedupStrings(urls))
	if err != nil {
		return nil, nil, err
	}

	tx, err := r.st.W.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()

	customGroup := strings.TrimSpace(opts.CustomGroup)
	saved := make([]BookSource, 0, len(opts.Sources))
	var itemErrs []BatchImportError

	for i, src := range opts.Sources {
		if err := src.Normalize(); err != nil {
			itemErrs = append(itemErrs, BatchImportError{Index: i, Name: src.BookSourceName, Error: err.Error()})
			continue
		}
		if !src.IsSupportedSource() {
			itemErrs = append(itemErrs, BatchImportError{
				Index: i,
				Name:  src.BookSourceName,
				Error: fmt.Sprintf("unsupported bookSourceType %d", src.BookSourceType),
			})
			continue
		}
		if feat, ok := SourceRequiresBrowser(src); ok {
			itemErrs = append(itemErrs, BatchImportError{
				Index: i,
				Name:  src.BookSourceName,
				Error: fmt.Sprintf("source requires browser capability (%s)", feat),
			})
			continue
		}
		// Security invariant: manual imports are NEVER trusted and do not belong to a RuleSub.
		src.IsTrusted = false
		src.SubID = ""

		if stored, ok := existing[src.BookSourceURL]; ok {
			if opts.KeepName {
				src.BookSourceName = stored.BookSourceName
			}
			if opts.KeepGroup {
				src.BookSourceGroup = stored.BookSourceGroup
			}
			if opts.KeepEnabled {
				src.Enabled = stored.Enabled
				src.EnabledExplore = stored.EnabledExplore
			}
			src.CustomOrder = stored.CustomOrder
		}
		if customGroup != "" {
			if opts.AppendGroup {
				src.BookSourceGroup = AddGroupTokens(src.BookSourceGroup, customGroup)
			} else {
				src.BookSourceGroup = customGroup
			}
		}

		out, uerr := r.upsertSourceWith(ctx, tx, src, false)
		if uerr != nil {
			itemErrs = append(itemErrs, BatchImportError{Index: i, Name: src.BookSourceName, Error: uerr.Error()})
			continue
		}
		saved = append(saved, out)
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return saved, itemErrs, nil
}

// ReplaceRuleImportPreviewItem represents one importable replace rule classified against stored rules.
type ReplaceRuleImportPreviewItem struct {
	Index  int         `json:"index"`
	Status string      `json:"status"` // new | update | existing
	Rule   ReplaceRule `json:"rule"`
}

// ReplaceRuleImportPreview holds the full dry-run replace-rule import preview response.
type ReplaceRuleImportPreview struct {
	Items   []ReplaceRuleImportPreviewItem `json:"items"`
	Skipped []SkippedImport                `json:"skipped"`
}

// PreviewReplaceRuleImport parses a ReplaceRule JSON object or array and classifies each entry
// against stored rules without writing to SQLite.
func (r *Repo) PreviewReplaceRuleImport(ctx context.Context, raw []byte) (ReplaceRuleImportPreview, error) {
	trimmed := trimBOMJSONBytes(raw)
	if len(trimmed) == 0 {
		return ReplaceRuleImportPreview{}, errors.New("empty ReplaceRule JSON")
	}

	var parsed []ReplaceRule
	skipped := make([]SkippedImport, 0)
	parseOne := func(idx int, elem []byte) {
		rules, err := ParseReplaceRulesJSON(elem)
		if err != nil {
			skipped = append(skipped, SkippedImport{Index: idx, Reason: "invalid", Detail: err.Error()})
			return
		}
		for _, rl := range rules {
			if strings.TrimSpace(rl.Pattern) == "" {
				skipped = append(skipped, SkippedImport{Index: idx, Name: rl.Name, Reason: "invalid", Detail: "replace rule pattern is required"})
				continue
			}
			if rl.Name == "" {
				rl.Name = rl.Pattern
			}
			if rl.TimeoutMs <= 0 {
				rl.TimeoutMs = 50
			}
			rl.OrigIndex = idx
			parsed = append(parsed, rl)
		}
	}

	switch trimmed[0] {
	case '[':
		if err := streamJSONArrayElements(trimmed, "invalid ReplaceRule JSON array", func(idx int, elem json.RawMessage) {
			parseOne(idx, elem)
		}); err != nil {
			return ReplaceRuleImportPreview{}, err
		}
	case '{':
		parseOne(0, trimmed)
	default:
		return ReplaceRuleImportPreview{}, errors.New("expected ReplaceRule JSON object or array")
	}

	existingList, err := r.ListReplaceRules(ctx, false)
	if err != nil {
		return ReplaceRuleImportPreview{}, err
	}
	byID := make(map[string]ReplaceRule, len(existingList))
	byPatternName := make(map[string]ReplaceRule, len(existingList))
	for _, e := range existingList {
		byID[e.ID] = e
		byPatternName[e.Name+"\x00"+e.Pattern] = e
	}

	items := make([]ReplaceRuleImportPreviewItem, 0, len(parsed))
	for _, rl := range parsed {
		status := "new"
		var prev ReplaceRule
		found := false
		if rl.ID != "" {
			prev, found = byID[rl.ID]
		}
		if !found {
			prev, found = byPatternName[rl.Name+"\x00"+rl.Pattern]
		}
		if found {
			if rl.ID == "" {
				rl.ID = prev.ID
			}
			if replaceRulesEqual(prev, rl) {
				status = "existing"
			} else {
				status = "update"
			}
		}
		items = append(items, ReplaceRuleImportPreviewItem{
			Index:  rl.OrigIndex,
			Status: status,
			Rule:   rl,
		})
	}
	return ReplaceRuleImportPreview{Items: items, Skipped: skipped}, nil
}

func replaceRulesEqual(a, b ReplaceRule) bool {
	return a.Name == b.Name &&
		a.Group == b.Group &&
		a.Pattern == b.Pattern &&
		a.Replacement == b.Replacement &&
		a.Scope == b.Scope &&
		a.ScopeTitle == b.ScopeTitle &&
		a.ScopeContent == b.ScopeContent &&
		a.ExcludeScope == b.ExcludeScope &&
		a.IsEnabled == b.IsEnabled &&
		a.IsRegex == b.IsRegex &&
		a.TimeoutMs == b.TimeoutMs
}

// CommitReplaceRuleImport imports selected replace rules atomically with Legado customGroup options.
func (r *Repo) CommitReplaceRuleImport(ctx context.Context, rules []ReplaceRule, customGroup string, appendGroup bool) ([]ReplaceRule, []BatchImportError, error) {
	if len(rules) == 0 {
		return nil, nil, errors.New("rules must not be empty")
	}
	tx, err := r.st.W.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()

	customGroup = strings.TrimSpace(customGroup)
	saved := make([]ReplaceRule, 0, len(rules))
	var itemErrs []BatchImportError
	for i, rl := range rules {
		if strings.TrimSpace(rl.Pattern) == "" {
			itemErrs = append(itemErrs, BatchImportError{Index: i, Name: rl.Name, Error: "replace rule pattern is required"})
			continue
		}
		if len(rl.Pattern) > maxReplacePatternBytes {
			itemErrs = append(itemErrs, BatchImportError{Index: i, Name: rl.Name, Error: fmt.Sprintf("replace rule pattern exceeds %d bytes", maxReplacePatternBytes)})
			continue
		}
		if len(rl.Replacement) > maxReplaceReplBytes {
			itemErrs = append(itemErrs, BatchImportError{Index: i, Name: rl.Name, Error: fmt.Sprintf("replace rule replacement exceeds %d bytes", maxReplaceReplBytes)})
			continue
		}
		if rl.ID == "" {
			rl.ID = "rr_" + uuid.NewString()[:8]
		}
		if customGroup != "" {
			if appendGroup {
				rl.Group = AddGroupTokens(rl.Group, customGroup)
			} else {
				rl.Group = customGroup
			}
		}
		out, uerr := r.upsertReplaceRuleWith(ctx, tx, rl)
		if uerr != nil {
			itemErrs = append(itemErrs, BatchImportError{Index: i, Name: rl.Name, Error: uerr.Error()})
			continue
		}
		saved = append(saved, out)
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return saved, itemErrs, nil
}

func dedupStrings(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}
