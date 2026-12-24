package readest

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"bookroom/internal/apperr"
	"bookroom/internal/model"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

// Limits from Readest's libs/replicaSchemas.ts and libs/replicaSyncServer.ts.
const (
	maxPushBatch        = 100
	maxPullBatch        = 50
	maxFieldCount       = 64
	maxFieldsBytes      = 64 * 1024
	maxFilenameLen      = 255
	maxManifestBytes    = 1 << 20
	maxManifestFiles    = 4096
	maxReplicaIDLen     = 256
	maxKindLen          = 64
	hlcSkewTolerance    = 60 * time.Second
	pullPageSize        = 1000
	maxReplicaTieExtra  = 500
	maxReplicaPullBytes = 16 << 20 // 16 MiB cumulative response payload budget
	maxManifestFileSize = float64(int64(1) << 40)
	replicaKeyAlg       = "pbkdf2-600k-sha256"
	forgetKeysBatch     = 100
)

// replicaKinds is the server allowlist; every kind is at schema version 1 in Readest v0.12.20.
var replicaKinds = map[string]bool{
	"bookshelf": true, "dictionary": true, "font": true, "texture": true, "opds_catalog": true, "abs_server": true,
	"custom_translator": true, "translation_prompt": true, "custom_tts": true, "settings": true,
	"search_source": true,
}

// Replicas implements /api/sync/replicas and /api/sync/replica-keys.
type Replicas struct {
	st  *store.Store
	now func() time.Time
}

// NewReplicas builds the replica service.
func NewReplicas(st *store.Store) *Replicas { return &Replicas{st: st, now: time.Now} }

func replicaErr(status int, code, msg string, idx *int) *apperr.Error {
	return apperr.WithBody(status, model.ReplicaError{Error: msg, Code: model.ReplicaErrorCode(code), OffendingIndex: idx})
}

const legacySanitizedHLC = "0000000000000-00000000-legacy"

func isLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return len(s) > 0
}

// parseHLC validates canonical `<13-hex>-<8-hex>-<device>` HLC strings and returns the physical ms.
// Strictly lowercase hex guarantees lexicographical comparison matches chronological `(ms, counter)` order.
func parseHLC(h string) (int64, bool) {
	if len(h) < 24 || h[13] != '-' || h[22] != '-' {
		return 0, false
	}
	if !isLowerHex(h[:13]) || !isLowerHex(h[14:22]) {
		return 0, false
	}
	dev := h[23:]
	if len(dev) == 0 || len(dev) > 128 {
		return 0, false
	}
	for i := 0; i < len(dev); i++ {
		b := dev[i]
		if b <= 0x20 || b == 0x7f {
			return 0, false
		}
	}
	v, err := strconv.ParseInt(h[:13], 16, 64)
	if err != nil || v < 0 {
		return 0, false
	}
	return v, true
}

// hlcPhysicalMs reads the 13-hex-digit physical part of a canonical HLC.
func hlcPhysicalMs(h string) (int64, bool) {
	return parseHLC(h)
}

func isTrustedHLC(h string, nowMs int64) bool {
	p, ok := parseHLC(h)
	return ok && p <= nowMs+hlcSkewTolerance.Milliseconds()
}

func hlcMax(a, b *string) *string {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	case *a >= *b:
		return a
	}
	return b
}

type envelope map[string]json.RawMessage

func (e envelope) str(k string) (string, bool) {
	raw, ok := e[k]
	if !ok {
		return "", false
	}
	var s string
	return s, json.Unmarshal(raw, &s) == nil
}

// validEnvelope accepts {v, t, s} field envelopes. Top-level canonical HLC `t` and non-empty `s` are
// mandatory so every envelope participates safely in mergeFields and computeUpdatedAt; when v is an
// encrypted cipher object (carries "alg"), it must carry all five non-empty string fields {c, i, s, alg, h},
// matching ForgetKeys.
func envelopeValid(e envelope) bool {
	if e == nil {
		return false
	}
	if _, ok := e["v"]; !ok {
		return false
	}
	t, tok := e.str("t")
	s, sok := e.str("s")
	if !tok || !sok || s == "" {
		return false
	}
	if _, ok := parseHLC(t); !ok {
		return false
	}
	var v envelope
	if json.Unmarshal(e["v"], &v) == nil && v != nil {
		if _, enc := v["alg"]; enc {
			for _, k := range []string{"c", "i", "s", "alg", "h"} {
				val, ok := v.str(k)
				if !ok || val == "" {
					return false
				}
			}
		}
	}
	return true
}

func validEnvelope(raw json.RawMessage) bool {
	var e envelope
	if json.Unmarshal(raw, &e) != nil {
		return false
	}
	return envelopeValid(e)
}

func validateRow(row *model.ReplicaRow) (string, string) {
	code, msg, _, _ := validateRowParsed(row)
	return code, msg
}

// validateRowParsed validates row and returns the parsed field raw map + envelope cache so callers can
// reuse them for upper-skew checks and CRDT merging without re-parsing the same JSON.
func validateRowParsed(row *model.ReplicaRow) (string, string, map[string]json.RawMessage, map[string]envelope) {
	if len(row.Kind) > maxKindLen {
		return "VALIDATION", fmt.Sprintf("kind length %d exceeds MAX_KIND_LEN=%d", len(row.Kind), maxKindLen), nil, nil
	}
	if row.ReplicaId == "" {
		return "VALIDATION", "replica_id must not be empty", nil, nil
	}
	if len(row.ReplicaId) > maxReplicaIDLen {
		return "VALIDATION", fmt.Sprintf("replica_id length %d exceeds MAX_REPLICA_ID_LEN=%d", len(row.ReplicaId), maxReplicaIDLen), nil, nil
	}
	if row.SchemaVersion < 1 || row.SchemaVersion > 1 {
		return "SCHEMA_TOO_NEW", fmt.Sprintf("schemaVersion %d out of bounds [1, 1] for kind %s", row.SchemaVersion, row.Kind), nil, nil
	}
	if _, ok := parseHLC(row.UpdatedAtTs); !ok {
		return "VALIDATION", "malformed updated_at_ts HLC", nil, nil
	}
	if row.DeletedAtTs != nil && *row.DeletedAtTs != "" {
		if _, ok := parseHLC(*row.DeletedAtTs); !ok {
			return "VALIDATION", "malformed deleted_at_ts HLC", nil, nil
		}
	}
	if len(row.FieldsJsonb) > maxFieldsBytes {
		return "VALIDATION", fmt.Sprintf("fields_jsonb size %dB exceeds MAX_JSON_BYTES=%d", len(row.FieldsJsonb), maxFieldsBytes), nil, nil
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(row.FieldsJsonb, &fields) != nil || fields == nil {
		return "VALIDATION", "malformed field envelope", nil, nil
	}
	if len(fields) > maxFieldCount {
		return "VALIDATION", fmt.Sprintf("field count %d exceeds MAX_FIELD_COUNT=%d", len(fields), maxFieldCount), nil, nil
	}
	envs := make(map[string]envelope, len(fields))
	for k, raw := range fields {
		var e envelope
		if json.Unmarshal(raw, &e) != nil || !envelopeValid(e) {
			return "VALIDATION", "malformed field envelope", nil, nil
		}
		envs[k] = e
	}
	if !isAbsentOrNull(row.ManifestJsonb) {
		if len(row.ManifestJsonb) > maxManifestBytes {
			return "VALIDATION", fmt.Sprintf("manifest_jsonb size %dB exceeds MAX_MANIFEST_BYTES=%d", len(row.ManifestJsonb), maxManifestBytes), nil, nil
		}
		var m struct {
			Files []struct {
				Filename   *string  `json:"filename"`
				ByteSize   *float64 `json:"byteSize"`
				PartialMd5 *string  `json:"partialMd5"`
			} `json:"files"`
			SchemaVersion *float64 `json:"schemaVersion"`
		}
		if json.Unmarshal(row.ManifestJsonb, &m) != nil || m.Files == nil || m.SchemaVersion == nil {
			return "VALIDATION", "malformed manifest_jsonb", nil, nil
		}
		if math.IsNaN(*m.SchemaVersion) || math.IsInf(*m.SchemaVersion, 0) || *m.SchemaVersion < 1 || math.Trunc(*m.SchemaVersion) != *m.SchemaVersion {
			return "VALIDATION", "malformed manifest_jsonb schemaVersion", nil, nil
		}
		if len(m.Files) > maxManifestFiles {
			return "VALIDATION", fmt.Sprintf("manifest file count %d exceeds MAX_MANIFEST_FILES=%d", len(m.Files), maxManifestFiles), nil, nil
		}
		for _, f := range m.Files {
			if f.Filename == nil || f.ByteSize == nil || f.PartialMd5 == nil {
				return "VALIDATION", "malformed manifest_jsonb", nil, nil
			}
			bs := *f.ByteSize
			if math.IsNaN(bs) || math.IsInf(bs, 0) || bs < 0 || bs > maxManifestFileSize || math.Trunc(bs) != bs {
				return "VALIDATION", "manifest byteSize must be a non-negative integer", nil, nil
			}
			if reason := filenameProblem(*f.Filename); reason != "" {
				return "VALIDATION", fmt.Sprintf("manifest filename invalid: %s (%s)", *f.Filename, reason), nil, nil
			}
		}
	}
	return "", "", fields, envs
}

func filenameProblem(name string) string {
	switch {
	case name == "":
		return "empty"
	case len([]rune(name)) > maxFilenameLen:
		return "too long"
	case name == "." || name == "..":
		return "dot path"
	case strings.ContainsAny(name, `/\`):
		return "path separator"
	case strings.Contains(name, ".."):
		return "path traversal"
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return "control character"
		}
	}
	return ""
}

func fieldsWithinUpperSkew(raw json.RawMessage, nowMs int64) (string, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return "", false
	}
	envs := make(map[string]envelope, len(fields))
	for k, rawEnv := range fields {
		var e envelope
		if json.Unmarshal(rawEnv, &e) == nil && e != nil {
			envs[k] = e
		}
	}
	return fieldsUpperSkew(envs, nowMs)
}

func fieldsUpperSkew(envs map[string]envelope, nowMs int64) (string, bool) {
	for k, e := range envs {
		t, ok := e.str("t")
		if !ok || !isTrustedHLC(t, nowMs) {
			return k, false
		}
	}
	return "", true
}

// Push validates and merges replica rows (crdt_merge_replica, Readest migration 005).
func (r *Replicas) Push(ctx context.Context, userID string, rows []model.ReplicaRow) ([]model.ReplicaRow, error) {
	if len(rows) > maxPushBatch {
		return nil, replicaErr(http.StatusRequestEntityTooLarge, "VALIDATION", fmt.Sprintf("batch size %d exceeds MAX_PUSH_BATCH=%d", len(rows), maxPushBatch), nil)
	}
	nowMs := r.now().UnixMilli()
	skewOK := func(h string) bool {
		p, ok := hlcPhysicalMs(h)
		return ok && p >= nowMs-hlcSkewTolerance.Milliseconds() && p <= nowMs+hlcSkewTolerance.Milliseconds()
	}
	prepared := make([]parsedFields, len(rows))
	for i := range rows {
		row := &rows[i]
		idx := new(i)
		if row.UserId != userID {
			return nil, replicaErr(http.StatusForbidden, "AUTH", fmt.Sprintf("row[%d].user_id does not match authenticated user", i), idx)
		}
		if !replicaKinds[row.Kind] {
			return nil, replicaErr(http.StatusUnprocessableEntity, "UNKNOWN_KIND", fmt.Sprintf("row[%d].kind=%s is not in the server allowlist", i, row.Kind), idx)
		}
		code, msg, rawFields, envs := validateRowParsed(row)
		if code != "" {
			return nil, replicaErr(http.StatusUnprocessableEntity, code, fmt.Sprintf("row[%d] %s", i, msg), idx)
		}
		if !skewOK(row.UpdatedAtTs) {
			return nil, replicaErr(http.StatusConflict, "CLOCK_SKEW", fmt.Sprintf("row[%d].updated_at_ts physical time is outside ±%dms of server", i, hlcSkewTolerance.Milliseconds()), idx)
		}
		if row.DeletedAtTs != nil && *row.DeletedAtTs != "" && !skewOK(*row.DeletedAtTs) {
			return nil, replicaErr(http.StatusConflict, "CLOCK_SKEW", fmt.Sprintf("row[%d].deleted_at_ts physical time is outside ±%dms of server", i, hlcSkewTolerance.Milliseconds()), idx)
		}
		if badField, ok := fieldsUpperSkew(envs, nowMs); !ok {
			return nil, replicaErr(http.StatusConflict, "CLOCK_SKEW", fmt.Sprintf("row[%d] field %q HLC exceeds +%dms server skew", i, badField, hlcSkewTolerance.Milliseconds()), idx)
		}
		prepared[i] = parsedFields{raw: rawFields, envs: envs}
	}
	out := make([]model.ReplicaRow, 0, len(rows))
	err := r.st.Tx(ctx, func(q *db.Queries) error {
		for i := range rows {
			merged, err := mergeReplica(ctx, q, &rows[i], &prepared[i], nowMs)
			if err != nil {
				return err
			}
			out = append(out, replicaRow(merged))
		}
		return nil
	})
	return out, err
}

func mergeReplica(ctx context.Context, q *db.Queries, in *model.ReplicaRow, inParsed *parsedFields, nowMs int64) (*db.Replica, error) {
	incoming := db.Replica{
		UserID: in.UserId, Kind: in.Kind, ReplicaID: in.ReplicaId, FieldsJsonb: "{}", ManifestJsonb: rawJSON(in.ManifestJsonb),
		DeletedAtTs: nonEmptyPtr(in.DeletedAtTs), Reincarnation: in.Reincarnation, UpdatedAtTs: in.UpdatedAtTs,
		SchemaVersion: int64(in.SchemaVersion), CreatedAt: nowMs, ModifiedAt: nowMs,
	}
	if f := rawJSON(in.FieldsJsonb); f != nil {
		incoming.FieldsJsonb = *f
	}
	stored, err := q.GetReplica(ctx, db.GetReplicaParams{UserID: in.UserId, Kind: in.Kind, ReplicaID: in.ReplicaId})
	row := &incoming
	if err == nil {
		storedParsed := parseFieldsString(stored.FieldsJsonb)
		row = mergeReplicaRowsWithParsed(&stored, &incoming, &storedParsed, inParsed, nowMs)
	} else if !store.IsNotFound(err) {
		return nil, err
	}
	return row, q.UpsertReplica(ctx, db.UpsertReplicaParams{
		UserID: row.UserID, Kind: row.Kind, ReplicaID: row.ReplicaID, FieldsJsonb: row.FieldsJsonb,
		ManifestJsonb: row.ManifestJsonb, DeletedAtTs: row.DeletedAtTs, Reincarnation: row.Reincarnation,
		UpdatedAtTs: row.UpdatedAtTs, SchemaVersion: row.SchemaVersion, CreatedAt: row.CreatedAt, ModifiedAt: row.ModifiedAt,
	})
}

type parsedFields struct {
	raw     map[string]json.RawMessage
	envs    map[string]envelope
	invalid bool
}

func parseFieldsString(rawJSONStr string) parsedFields {
	var m map[string]json.RawMessage
	if json.Unmarshal([]byte(rawJSONStr), &m) != nil || m == nil {
		return parsedFields{raw: map[string]json.RawMessage{}, envs: map[string]envelope{}, invalid: true}
	}
	p := parsedFields{raw: m, envs: make(map[string]envelope, len(m))}
	for k, raw := range m {
		var e envelope
		if json.Unmarshal(raw, &e) == nil && e != nil {
			p.envs[k] = e
		}
	}
	return p
}

// sanitizeParsedFields repairs legacy field envelopes in place; it returns true if any entry changed.
func sanitizeParsedFields(p *parsedFields, nowMs int64) bool {
	changed := false
	if p.invalid {
		p.raw = map[string]json.RawMessage{}
		p.envs = map[string]envelope{}
		p.invalid = false
		changed = true
	}
	for k := range p.raw {
		e := p.envs[k]
		if e == nil {
			delete(p.raw, k)
			delete(p.envs, k)
			changed = true
			continue
		}
		t, tok := e.str("t")
		s, sok := e.str("s")
		if !tok || !isTrustedHLC(t, nowMs) {
			e["t"], _ = json.Marshal(legacySanitizedHLC)
			if !sok || s == "" {
				e["s"], _ = json.Marshal("legacy")
			}
			b, _ := json.Marshal(e)
			p.raw[k] = b
			p.envs[k] = e
			changed = true
		}
	}
	return changed
}

func sanitizeFieldsMap(rawJSONStr string, nowMs int64) (map[string]json.RawMessage, bool) {
	p := parseFieldsString(rawJSONStr)
	changed := sanitizeParsedFields(&p, nowMs)
	return p.raw, changed
}

// sanitizeReplicaRowParsed repairs legacy malformed or over-skew HLC values using an already-parsed field map.
func sanitizeReplicaRowParsed(r *db.Replica, p *parsedFields, nowMs int64) *db.Replica {
	out := *r
	if sanitizeParsedFields(p, nowMs) {
		out.FieldsJsonb = marshalFields(p.raw)
	}
	if out.DeletedAtTs != nil && *out.DeletedAtTs != "" && !isTrustedHLC(*out.DeletedAtTs, nowMs) {
		out.DeletedAtTs = new(legacySanitizedHLC)
	}
	if !isTrustedHLC(out.UpdatedAtTs, nowMs) {
		recomputed := computeUpdatedAtParsed(p, out.DeletedAtTs, nowMs)
		if !isTrustedHLC(recomputed, nowMs) {
			recomputed = legacySanitizedHLC
		}
		out.UpdatedAtTs = recomputed
	}
	return &out
}

// sanitizeReplicaRow repairs legacy malformed or over-skew HLC values stored before HLC validation existed.
func sanitizeReplicaRow(r *db.Replica, nowMs int64) *db.Replica {
	p := parseFieldsString(r.FieldsJsonb)
	return sanitizeReplicaRowParsed(r, &p, nowMs)
}

// mergeReplicaRows is the ON CONFLICT branch of crdt_merge_replica.
func mergeReplicaRows(r, ex *db.Replica, nowMs int64) *db.Replica {
	rp := parseFieldsString(r.FieldsJsonb)
	xp := parseFieldsString(ex.FieldsJsonb)
	return mergeReplicaRowsWithParsed(r, ex, &rp, &xp, nowMs)
}

func mergeReplicaRowsWithParsed(r, ex *db.Replica, rp, xp *parsedFields, nowMs int64) *db.Replica {
	sr := sanitizeReplicaRowParsed(r, rp, nowMs)
	sx := sanitizeReplicaRowParsed(ex, xp, nowMs)
	out := *sr
	rawFields, envFields := mergeParsedFields(rp, xp, nowMs)
	out.FieldsJsonb = marshalFields(rawFields)
	deleted := hlcMax(sr.DeletedAtTs, sx.DeletedAtTs)
	out.DeletedAtTs = deleted
	alive := func(updated string) bool { return deleted == nil || updated > *deleted }
	switch {
	case sr.Reincarnation == nil && sx.Reincarnation == nil:
		out.Reincarnation = nil
	case sr.Reincarnation != nil && sx.Reincarnation == nil:
		out.Reincarnation = keepIf(sr.Reincarnation, alive(sr.UpdatedAtTs))
	case sr.Reincarnation == nil:
		out.Reincarnation = keepIf(sx.Reincarnation, alive(sx.UpdatedAtTs))
	case sx.UpdatedAtTs > sr.UpdatedAtTs:
		out.Reincarnation = keepIf(sx.Reincarnation, alive(sx.UpdatedAtTs))
	default:
		out.Reincarnation = keepIf(sr.Reincarnation, alive(sr.UpdatedAtTs))
	}
	switch {
	case sx.ManifestJsonb == nil:
	case sr.ManifestJsonb == nil, sx.UpdatedAtTs > sr.UpdatedAtTs:
		out.ManifestJsonb = sx.ManifestJsonb
	}
	out.SchemaVersion = max(sr.SchemaVersion, sx.SchemaVersion)
	updated := hlcMax(&sr.UpdatedAtTs, &sx.UpdatedAtTs)
	mergedParsed := parsedFields{raw: rawFields, envs: envFields}
	out.UpdatedAtTs = *hlcMax(updated, new(computeUpdatedAtParsed(&mergedParsed, deleted, nowMs)))
	out.ModifiedAt = nowMs
	return &out
}

func keepIf(v *string, ok bool) *string {
	if ok {
		return v
	}
	return nil
}

// mergeFields is crdt_merge_fields: per field the envelope with the greater canonical HLC `t` wins, ties
// broken by the greater device id `s`; envelopes with invalid or out-of-skew `t` never overwrite valid ones.
func mergeFields(local, remote string, nowMs int64) string {
	lp := parseFieldsString(local)
	sanitizeParsedFields(&lp, nowMs)
	rp := parseFieldsString(remote)
	raw, _ := mergeParsedFields(&lp, &rp, nowMs)
	return marshalFields(raw)
}

func mergeParsedFields(local, remote *parsedFields, nowMs int64) (map[string]json.RawMessage, map[string]envelope) {
	raw := make(map[string]json.RawMessage, len(local.raw)+len(remote.raw))
	envs := make(map[string]envelope, len(local.raw)+len(remote.raw))
	for k, v := range local.raw {
		raw[k] = v
		if e := local.envs[k]; e != nil {
			envs[k] = e
		}
	}
	for k, rEnv := range remote.raw {
		re := remote.envs[k]
		if re == nil {
			continue
		}
		rt, rok := re.str("t")
		if !rok || !isTrustedHLC(rt, nowMs) {
			continue
		}
		lRaw, ok := raw[k]
		if !ok {
			raw[k] = rEnv
			envs[k] = re
			continue
		}
		le := envs[k]
		if le == nil {
			var e envelope
			if json.Unmarshal(lRaw, &e) == nil && e != nil {
				le = e
				envs[k] = e
			}
		}
		lt, lok := "", false
		if le != nil {
			lt, lok = le.str("t")
		}
		if !lok || !isTrustedHLC(lt, nowMs) {
			raw[k] = rEnv
			envs[k] = re
			continue
		}
		if rt > lt {
			raw[k] = rEnv
			envs[k] = re
		} else if rt == lt {
			ls, _ := le.str("s")
			rs, _ := re.str("s")
			if rs > ls {
				raw[k] = rEnv
				envs[k] = re
			}
		}
	}
	return raw, envs
}

func marshalFields(m map[string]json.RawMessage) string {
	b, _ := json.Marshal(m)
	return string(b)
}

// computeUpdatedAt is crdt_compute_updated_at: the greatest valid, in-skew field HLC, at least the deletion HLC.
func computeUpdatedAt(fields string, deleted *string, nowMs int64) string {
	p := parseFieldsString(fields)
	return computeUpdatedAtParsed(&p, deleted, nowMs)
}

func computeUpdatedAtParsed(p *parsedFields, deleted *string, nowMs int64) string {
	result := "0000000000000-00000000-"
	if deleted != nil && isTrustedHLC(*deleted, nowMs) && *deleted > result {
		result = *deleted
	}
	for _, e := range p.envs {
		if t, ok := e.str("t"); ok && isTrustedHLC(t, nowMs) && t > result {
			result = t
		}
	}
	return result
}

func replicaRow(r *db.Replica) model.ReplicaRow {
	out := model.ReplicaRow{
		UserId: r.UserID, Kind: r.Kind, ReplicaId: r.ReplicaID, FieldsJsonb: json.RawMessage(r.FieldsJsonb),
		ManifestJsonb: json.RawMessage("null"), DeletedAtTs: r.DeletedAtTs, Reincarnation: r.Reincarnation,
		UpdatedAtTs: r.UpdatedAtTs, SchemaVersion: int(r.SchemaVersion),
		CreatedAt: isoMillis(&r.CreatedAt), ModifiedAt: isoMillis(&r.ModifiedAt),
	}
	if r.ManifestJsonb != nil {
		out.ManifestJsonb = json.RawMessage(*r.ManifestJsonb)
	}
	return out
}

func replicaRowByteSize(r *db.Replica) int64 {
	n := int64(len(r.UserID) + len(r.Kind) + len(r.ReplicaID) + len(r.FieldsJsonb) + len(r.UpdatedAtTs))
	if r.ManifestJsonb != nil {
		n += int64(len(*r.ManifestJsonb))
	}
	if r.DeletedAtTs != nil {
		n += int64(len(*r.DeletedAtTs))
	}
	if r.Reincarnation != nil {
		n += int64(len(*r.Reincarnation))
	}
	return n
}

// Pull returns up to 1000 rows of one kind after an HLC cursor (or composite `<hlc>|<replica_id>` cursor),
// bounded by both tie-completion row cap and cumulative response byte budget.
func (r *Replicas) Pull(ctx context.Context, userID, kind string, since *string) ([]model.ReplicaRow, error) {
	if kind == "" {
		return nil, replicaErr(http.StatusBadRequest, "VALIDATION", "kind query parameter required", nil)
	}
	if !replicaKinds[kind] {
		return nil, replicaErr(http.StatusUnprocessableEntity, "UNKNOWN_KIND", fmt.Sprintf("kind=%s is not in the server allowlist", kind), nil)
	}
	var (
		rows       []db.Replica
		err        error
		hasAfterID bool
		sinceHLC   string
		afterID    string
	)
	if since != nil && *since != "" {
		s := *since
		if hlcPart, idPart, ok := strings.Cut(s, "|"); ok {
			if _, valid := parseHLC(hlcPart); !valid || idPart == "" || len(idPart) > maxReplicaIDLen {
				return nil, replicaErr(http.StatusBadRequest, "VALIDATION", "malformed since HLC cursor", nil)
			}
			hasAfterID = true
			sinceHLC = hlcPart
			afterID = idPart
		} else {
			if _, valid := parseHLC(s); !valid {
				return nil, replicaErr(http.StatusBadRequest, "VALIDATION", "malformed since HLC cursor", nil)
			}
			sinceHLC = s
		}
	}
	if hasAfterID {
		rows, err = r.st.Q.PullReplicasAfter(ctx, db.PullReplicasAfterParams{
			UserID: userID, Kind: kind, SinceTs: sinceHLC, AfterID: afterID,
		})
	} else {
		var cursor any
		if sinceHLC != "" {
			cursor = sinceHLC
		}
		rows, err = r.st.Q.PullReplicas(ctx, db.PullReplicasParams{UserID: userID, Kind: kind, Since: cursor})
	}
	if err != nil {
		return nil, err
	}

	// Enforce cumulative response byte budget across the fetched page (always keeping at least 1 row).
	var totalBytes int64
	byteCapHit := false
	for i := range rows {
		sz := replicaRowByteSize(&rows[i])
		if i > 0 && totalBytes+sz > maxReplicaPullBytes {
			rows = rows[:i]
			byteCapHit = true
			break
		}
		totalBytes += sz
	}

	tieCapHit := false
	if !byteCapHit && !hasAfterID && len(rows) == pullPageSize {
		// Complete the page to its trailing updated_at_ts with a strict SQL LIMIT and byte budget.
		trailing := rows[len(rows)-1]
		extra, err := r.st.Q.ReplicasAtUpdatedAt(ctx, db.ReplicasAtUpdatedAtParams{
			UserID:      userID,
			Kind:        kind,
			UpdatedAtTs: trailing.UpdatedAtTs,
			AfterID:     trailing.ReplicaID,
			Lim:         maxReplicaTieExtra + 1,
		})
		if err != nil {
			return nil, err
		}
		if len(extra) > maxReplicaTieExtra {
			tieCapHit = true
		} else {
			for i := range extra {
				sz := replicaRowByteSize(&extra[i])
				if totalBytes+sz > maxReplicaPullBytes {
					byteCapHit = true
					break
				}
				totalBytes += sz
				rows = append(rows, extra[i])
			}
		}
	}

	// If an incomplete trailing HLC tie group hit either the row cap or byte budget, withhold
	// the trailing HLC group when earlier rows exist so a strict `> cursor` skips nothing.
	// When the entire page shares a single HLC (cut == 0), return the bounded slice (<= pullPageSize
	// and <= maxReplicaPullBytes) so callers make progress via composite `<hlc>|<replica_id>` cursors.
	if (tieCapHit || byteCapHit) && len(rows) > 0 {
		trailingTS := rows[len(rows)-1].UpdatedAtTs
		cut := len(rows)
		for cut > 0 && rows[cut-1].UpdatedAtTs == trailingTS {
			cut--
		}
		if cut > 0 {
			rows = rows[:cut]
		} else if len(rows) > pullPageSize {
			rows = rows[:pullPageSize]
		}
	}

	nowMs := r.now().UnixMilli()
	out := make([]model.ReplicaRow, len(rows))
	for i := range rows {
		out[i] = replicaRow(sanitizeReplicaRow(&rows[i], nowMs))
	}
	return out, nil
}

// PullBatch serves a `{cursors: [...]}` body.
func (r *Replicas) PullBatch(ctx context.Context, userID string, cursors []model.ReplicaCursor) ([]model.ReplicaPullResult, error) {
	if len(cursors) > maxPullBatch {
		return nil, replicaErr(http.StatusRequestEntityTooLarge, "VALIDATION", fmt.Sprintf("cursors.length %d exceeds MAX_PULL_BATCH=%d", len(cursors), maxPullBatch), nil)
	}
	seen := map[string]bool{}
	for i, c := range cursors {
		idx := new(i)
		switch {
		case c.Kind == "":
			return nil, replicaErr(http.StatusBadRequest, "VALIDATION", fmt.Sprintf("cursors[%d].kind must be a non-empty string", i), idx)
		case !replicaKinds[c.Kind]:
			return nil, replicaErr(http.StatusUnprocessableEntity, "UNKNOWN_KIND", fmt.Sprintf("cursors[%d].kind=%s is not in the server allowlist", i, c.Kind), idx)
		case seen[c.Kind]:
			return nil, replicaErr(http.StatusBadRequest, "VALIDATION", fmt.Sprintf("cursors[%d].kind=%s is duplicated in the batch", i, c.Kind), idx)
		}
		seen[c.Kind] = true
	}
	out := make([]model.ReplicaPullResult, 0, len(cursors))
	for _, c := range cursors {
		rows, err := r.Pull(ctx, userID, c.Kind, c.Since)
		if err != nil {
			return nil, err
		}
		out = append(out, model.ReplicaPullResult{Kind: c.Kind, Rows: rows})
	}
	return out, nil
}

// ListKeys lists encryption salts.
func (r *Replicas) ListKeys(ctx context.Context, userID string) ([]model.ReplicaKey, error) {
	rows, err := r.st.Q.ListReplicaKeys(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make([]model.ReplicaKey, len(rows))
	for i, k := range rows {
		out[i] = model.ReplicaKey{SaltId: k.SaltID, Alg: k.Alg, Salt: base64.StdEncoding.EncodeToString(k.Salt), CreatedAt: *isoMillis(&k.CreatedAt)}
	}
	return out, nil
}

// CreateKey creates a 32-byte salt.
func (r *Replicas) CreateKey(ctx context.Context, userID, alg string) (model.ReplicaKey, error) {
	if alg != replicaKeyAlg {
		return model.ReplicaKey{}, replicaErr(http.StatusUnprocessableEntity, "UNSUPPORTED_ALG", "Unsupported alg: "+alg, nil)
	}
	salt := make([]byte, 32)
	if _, err := rand.Read(salt); err != nil {
		return model.ReplicaKey{}, err
	}
	now := r.now().UnixMilli()
	k := db.ReplicaKey{UserID: userID, SaltID: uuid.NewString(), Alg: alg, Salt: salt, CreatedAt: now}
	if err := r.st.WQ.CreateReplicaKey(ctx, db.CreateReplicaKeyParams(k)); err != nil {
		return model.ReplicaKey{}, err
	}
	return model.ReplicaKey{SaltId: k.SaltID, Alg: alg, Salt: base64.StdEncoding.EncodeToString(salt), CreatedAt: *isoMillis(&now)}, nil
}

// ForgetKeys drops every salt and every field whose value is an encrypted envelope (replica_keys_forget).
// Rows are paged in key order and field updates committed in bounded batches so large replica libraries
// never hold one giant transaction or unbounded decoded map.
func (r *Replicas) ForgetKeys(ctx context.Context, userID string) error {
	now := r.now().UnixMilli()
	const query = `SELECT kind, replica_id, fields_jsonb FROM replicas
WHERE user_id = ? AND (kind > ? OR (kind = ? AND replica_id > ?))
ORDER BY kind, replica_id LIMIT ?`
	type fieldUpdate struct {
		kind, replicaID, fieldsJSON string
	}
	lastKind, lastID := "", ""
	for {
		rows, err := r.st.R.QueryContext(ctx, query, userID, lastKind, lastKind, lastID, forgetKeysBatch)
		if err != nil {
			return err
		}
		updates := make([]fieldUpdate, 0, forgetKeysBatch)
		scanned := 0
		for rows.Next() {
			var kind, replicaID, fieldsJSON string
			if err := rows.Scan(&kind, &replicaID, &fieldsJSON); err != nil {
				rows.Close()
				return err
			}
			scanned++
			lastKind, lastID = kind, replicaID
			var fields map[string]json.RawMessage
			if json.Unmarshal([]byte(fieldsJSON), &fields) != nil {
				continue
			}
			kept := make(map[string]json.RawMessage, len(fields))
			dropped := false
			for k, raw := range fields {
				var e envelope
				if json.Unmarshal(raw, &e) == nil && e != nil {
					var v map[string]json.RawMessage
					if json.Unmarshal(e["v"], &v) == nil && v != nil {
						if _, enc := v["alg"]; enc {
							dropped = true
							continue
						}
					}
				}
				kept[k] = raw
			}
			if dropped {
				updates = append(updates, fieldUpdate{kind: kind, replicaID: replicaID, fieldsJSON: marshalFields(kept)})
			}
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(updates) > 0 {
			if err := r.st.Tx(ctx, func(q *db.Queries) error {
				for _, u := range updates {
					if err := q.SetReplicaFields(ctx, db.SetReplicaFieldsParams{
						FieldsJsonb: u.fieldsJSON, ModifiedAt: now, UserID: userID, Kind: u.kind, ReplicaID: u.replicaID,
					}); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				return err
			}
		}
		if scanned < forgetKeysBatch {
			break
		}
	}
	return r.st.WQ.DeleteReplicaKeys(ctx, userID)
}
