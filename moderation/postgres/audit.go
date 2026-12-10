package postgres

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	m "github.com/StuHelper/stuhelper-services/moderation"
	"github.com/StuHelper/stuhelper-services/moderation/postgres/internal/db"
	"github.com/jackc/pgx/v5"
)

var _ m.AuditReader = (*Repository)(nil)

func encodeAuditSnapshot(epoch, expires int64, visibility string) (string, error) {
	prefix := strconv.FormatInt(epoch, 10) + "|" + strconv.FormatInt(expires, 10) + "|"
	if len(prefix)+len(visibility) <= 256 {
		return prefix + visibility, nil
	}
	parts := strings.Split(visibility, ":")
	if len(parts) != 3 {
		return "", m.ErrUnavailable
	}
	xmin, err := strconv.ParseUint(parts[0], 10, 64)
	if err != nil {
		return "", m.ErrUnavailable
	}
	xmax, err := strconv.ParseUint(parts[1], 10, 64)
	if err != nil || xmax < xmin {
		return "", m.ErrUnavailable
	}
	var xips []uint64
	if parts[2] != "" {
		items := strings.Split(parts[2], ",")
		xips = make([]uint64, 0, len(items))
		for _, item := range items {
			x, err := strconv.ParseUint(item, 10, 64)
			if err != nil || x < xmin || x >= xmax {
				return "", m.ErrUnavailable
			}
			xips = append(xips, x)
		}
		slices.Sort(xips)
		for i := 1; i < len(xips); i++ {
			if xips[i] <= xips[i-1] {
				return "", m.ErrUnavailable
			}
		}
	}
	buf := make([]byte, 0, 16+len(xips)*2)
	buf = binary.AppendUvarint(buf, xmin)
	buf = binary.AppendUvarint(buf, xmax-xmin)
	buf = binary.AppendUvarint(buf, uint64(len(xips)))
	prev := xmin
	for i, x := range xips {
		if i == 0 {
			buf = binary.AppendUvarint(buf, x-prev)
		} else {
			buf = binary.AppendUvarint(buf, x-prev-1)
		}
		prev = x
	}
	compact := prefix + "~" + base64.RawURLEncoding.EncodeToString(buf)
	if len(compact) > 256 {
		return "", m.ErrUnavailable
	}
	return compact, nil
}

func decodeAuditVisibility(token string) (string, error) {
	if !strings.HasPrefix(token, "~") {
		for _, r := range token {
			if (r < '0' || r > '9') && r != ':' && r != ',' {
				return "", m.ErrUnavailable
			}
		}
		return token, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(token[1:])
	if err != nil {
		return "", m.ErrUnavailable
	}
	readVarint := func() (uint64, bool) {
		v, n := binary.Uvarint(raw)
		if n <= 0 {
			return 0, false
		}
		raw = raw[n:]
		return v, true
	}
	xmin, ok := readVarint()
	if !ok {
		return "", m.ErrUnavailable
	}
	span, ok := readVarint()
	if !ok || xmin+span < xmin {
		return "", m.ErrUnavailable
	}
	xmax := xmin + span
	count, ok := readVarint()
	if !ok || count > 512 {
		return "", m.ErrUnavailable
	}
	var b strings.Builder
	b.WriteString(strconv.FormatUint(xmin, 10))
	b.WriteByte(':')
	b.WriteString(strconv.FormatUint(xmax, 10))
	b.WriteByte(':')
	prev := xmin
	for i := uint64(0); i < count; i++ {
		delta, ok := readVarint()
		if !ok {
			return "", m.ErrUnavailable
		}
		var x uint64
		if i == 0 {
			x = prev + delta
			if x < prev {
				return "", m.ErrUnavailable
			}
		} else {
			x = prev + delta + 1
			if x <= prev {
				return "", m.ErrUnavailable
			}
		}
		if x >= xmax {
			return "", m.ErrUnavailable
		}
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatUint(x, 10))
		prev = x
	}
	if len(raw) != 0 {
		return "", m.ErrUnavailable
	}
	return b.String(), nil
}

func auditClean(s string, max int) bool {
	if len(s) == 0 || len(s) > max || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func auditQueryValid(q m.AuditRequest) bool {
	if q.Limit < 1 || q.Limit > 101 || q.Until.IsZero() || (!q.From.IsZero() && !q.From.Before(q.Until)) || len(q.Snapshot) > 256 || !auditClean(q.Principal, 2048) || len(q.Scopes) > 256 {
		return false
	}
	for _, scope := range q.Scopes {
		if !auditClean(scope.School, 128) || !auditClean(scope.Group, 128) || !auditClean(scope.Module, 128) {
			return false
		}
	}
	for _, f := range []struct {
		s string
		n int
	}{{q.Actor, 2048}, {q.Target, 2048}, {q.Action, 128}} {
		if f.s != "" && !auditClean(f.s, f.n) {
			return false
		}
	}
	return q.Before == nil || (!q.Before.Time.IsZero() && auditClean(q.Before.Source, 64) && auditClean(q.Before.ID, 256))
}

// ReadAudit pins committed membership in a repeatable-read transaction. Cleanup
// changes the epoch, so subsequent pages cannot silently omit removed records.
func (r *Repository) ReadAudit(ctx context.Context, req m.AuditRequest) (m.AuditBatch, error) {
	out := m.AuditBatch{Records: []m.AuditRecord{}}
	if !auditQueryValid(req) {
		return out, m.ErrInput
	}
	if r == nil || r.Pool == nil {
		return out, m.ErrUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	tx, err := r.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return out, safe(err)
	}
	defer tx.Rollback(ctx)
	q := db.New(tx)
	meta, err := q.GetAuditRetentionEpochAndNow(ctx)
	if err != nil {
		return out, safe(err)
	}
	epoch, now := meta.Revision, meta.NowTs
	var visibility string
	expires := now.Add(15 * time.Minute).Unix()
	if req.Snapshot == "" {
		if visibility, err = q.GetCurrentSnapshotText(ctx); err != nil {
			return out, safe(err)
		}
		out.Snapshot, err = encodeAuditSnapshot(epoch, expires, visibility)
		if err != nil {
			return m.AuditBatch{}, err
		}
	} else {
		parts := strings.Split(req.Snapshot, "|")
		if len(parts) != 3 || parts[0] != strconv.FormatInt(epoch, 10) {
			return out, m.ErrUnavailable
		}
		expires, err = strconv.ParseInt(parts[1], 10, 64)
		if err != nil || expires <= now.Unix() || expires > now.Add(15*time.Minute).Unix() {
			return out, m.ErrUnavailable
		}
		visibility, err = decodeAuditVisibility(parts[2])
		if err != nil {
			return out, err
		}
		out.Snapshot = req.Snapshot
	}
	if len(out.Snapshot) > 256 {
		return m.AuditBatch{}, m.ErrUnavailable
	}
	if req.Scopes == nil {
		req.Scopes = []m.AuditScope{}
	}
	scopes, err := json.Marshal(req.Scopes)
	if err != nil {
		return out, m.ErrInput
	}
	hasFrom := !req.From.IsZero()
	hasBefore := req.Before != nil
	var beforeTime time.Time
	source, id := "", ""
	if req.Before != nil {
		beforeTime = req.Before.Time
		source = req.Before.Source
		id = req.Before.ID
	}
	rows, err := q.ReadAuditRecords(ctx, db.ReadAuditRecordsParams{
		Column1:  visibility,
		Column2:  scopes,
		Column3:  req.Actor,
		Column4:  req.Target,
		Column5:  req.Action,
		Column6:  hasFrom,
		Column7:  req.From,
		Column8:  req.Until,
		Column9:  hasBefore,
		Column10: beforeTime,
		Column11: source,
		Column12: id,
		Limit:    int32(req.Limit),
	})
	if err != nil {
		return out, safe(err)
	}
	for _, row := range rows {
		out.Records = append(out.Records, m.AuditRecord{
			Source:    "moderation",
			ID:        row.ID,
			Actor:     row.Actor,
			Target:    row.Target,
			Action:    row.Action,
			Scope:     m.AuditScope{School: row.School, Group: row.GroupID, Module: row.Module},
			Reason:    row.Reason,
			Result:    row.Result,
			CreatedAt: row.Time,
		})
	}
	return out, safe(tx.Commit(ctx))
}

func (t *transaction) saveAudit(e m.Event) error {
	result := e.Result
	if result == "" {
		result = "unknown"
	}
	if result != "success" && result != "failed" && result != "denied" && result != "unknown" {
		return m.ErrInput
	}
	if e.Reason != "" && !auditClean(e.Reason, 512) {
		return m.ErrInput
	}
	school, actor := e.SchoolID, e.Actor
	if school == "" {
		school = "*"
	}
	if actor == "" {
		actor = "unknown"
	}
	b, err := json.Marshal(e)
	if err != nil {
		return m.ErrInput
	}
	return safe(t.q.InsertAudit(t.ctx, db.InsertAuditParams{
		ID:     e.ID,
		Time:   e.At,
		Actor:  actor,
		Target: e.Subject,
		Action: e.Type,
		School: school,
		Reason: e.Reason,
		Result: result,
		Data:   b,
	}))
}
