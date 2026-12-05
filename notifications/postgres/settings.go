package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"

	n "github.com/StuHelper/stuhelper-services/notifications"
)

const settingsFields = `revision,read_retention_seconds,unread_retention_seconds,aggregation_seconds`
const currentSettingsQuery = `SELECT ` + settingsFields + ` FROM notifications.settings_revisions ORDER BY revision DESC LIMIT 1`

func scanSettings(row *sql.Row) (n.Settings, error) {
	var setting n.Settings
	err := row.Scan(&setting.Revision, &setting.ReadRetentionSeconds, &setting.UnreadRetentionSeconds, &setting.AggregationSeconds)
	return setting, safe(err)
}

func (r *Repository) InitializeSettings(ctx context.Context, initial n.Settings) error {
	db, err := r.db()
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO notifications.settings_revisions
		(revision, read_retention_seconds, unread_retention_seconds,aggregation_seconds,actor,request_digest)
		VALUES (1,$1,$2,$3,'','') ON CONFLICT (revision) DO NOTHING`,
		initial.ReadRetentionSeconds, initial.UnreadRetentionSeconds, initial.AggregationSeconds)
	return safe(err)
}

func (r *Repository) Settings(ctx context.Context) (n.Settings, error) {
	db, err := r.db()
	if err != nil {
		return n.Settings{}, err
	}
	return scanSettings(db.QueryRowContext(ctx, currentSettingsQuery))
}

func (r *Repository) UpdateSettings(ctx context.Context, actor, key string, desired n.Settings) (n.Settings, error) {
	db, err := r.db()
	if err != nil {
		return n.Settings{}, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return n.Settings{}, safe(err)
	}
	defer tx.Rollback()

	// Serialize appends and replay checks across all instances in this database.
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('notifications.settings_revisions'))`); err != nil {
		return n.Settings{}, safe(err)
	}
	hash := sha256.Sum256([]byte(key))
	digest := hex.EncodeToString(hash[:])
	saved, err := scanSettings(tx.QueryRowContext(ctx, `SELECT `+settingsFields+`
		FROM notifications.settings_revisions WHERE actor=$1 AND request_digest=$2`, actor, digest))
	switch {
	case err == nil:
		want := desired
		want.Revision++
		if saved != want {
			return n.Settings{}, n.ErrConflict
		}
		return saved, nil
	case !errors.Is(err, n.ErrNotFound):
		return n.Settings{}, err
	}
	before, err := scanSettings(tx.QueryRowContext(ctx, currentSettingsQuery))
	if errors.Is(err, n.ErrNotFound) {
		return n.Settings{}, n.ErrUnavailable
	}
	if err != nil {
		return n.Settings{}, err
	}
	if desired.Revision != before.Revision {
		return n.Settings{}, n.ErrSettingsRevision
	}
	old, err := json.Marshal(before)
	if err != nil {
		return n.Settings{}, n.ErrUnavailable
	}
	desired.Revision++
	_, err = tx.ExecContext(ctx, `INSERT INTO notifications.settings_revisions
		(revision,read_retention_seconds,unread_retention_seconds,aggregation_seconds,actor,request_digest,previous)
		VALUES ($1,$2,$3,$4,$5,$6,$7)`, desired.Revision, desired.ReadRetentionSeconds,
		desired.UnreadRetentionSeconds, desired.AggregationSeconds, actor, digest, old)
	if err != nil {
		return n.Settings{}, safe(err)
	}
	return desired, safe(tx.Commit())
}

func (r *Repository) ReadSettingsAudit(ctx context.Context, q n.SettingsAuditFilter) (n.SettingsAuditBatch, error) {
	if q.Limit < 1 || q.Limit > 101 || q.Until.IsZero() || !q.From.Before(q.Until) {
		return n.SettingsAuditBatch{}, n.ErrInput
	}
	db, err := r.db()
	if err != nil {
		return n.SettingsAuditBatch{}, err
	}
	var head int64
	if err = db.QueryRowContext(ctx, `SELECT COALESCE(MAX(revision),0) FROM notifications.settings_revisions`).Scan(&head); err != nil {
		return n.SettingsAuditBatch{}, safe(err)
	}
	snapshot := strconv.FormatInt(head, 10)
	if q.Snapshot != "" {
		bound, err := strconv.ParseInt(q.Snapshot, 10, 64)
		if err != nil || bound < 0 || bound > head || strconv.FormatInt(bound, 10) != q.Snapshot {
			return n.SettingsAuditBatch{}, n.ErrInput
		}
		head, snapshot = bound, q.Snapshot
	}
	before, revision := q.Until, int64(0)
	if q.Before != nil {
		before, revision = q.Before.Time, q.Before.BeforeRevision
	}
	rows, err := db.QueryContext(ctx, `
		SELECT revision, actor, occurred_at
		  FROM notifications.settings_revisions
		 WHERE revision BETWEEN 2 AND $1
		   AND occurred_at>=$2 AND occurred_at<$3
		   AND ($4='' OR actor=$4)
		   AND (occurred_at<$5 OR (occurred_at=$5 AND revision<$6))
		 ORDER BY occurred_at DESC, revision DESC LIMIT $7`,
		head, q.From, q.Until, q.Actor, before, revision, q.Limit)
	if err != nil {
		return n.SettingsAuditBatch{}, safe(err)
	}
	defer rows.Close()
	out := n.SettingsAuditBatch{Snapshot: snapshot, Records: []n.SettingsAuditRecord{}}
	for rows.Next() {
		var record n.SettingsAuditRecord
		if err := rows.Scan(&record.Revision, &record.Actor, &record.Time); err != nil {
			return n.SettingsAuditBatch{}, safe(err)
		}
		out.Records = append(out.Records, record)
	}
	if err = rows.Err(); err != nil {
		return n.SettingsAuditBatch{}, safe(err)
	}
	return out, nil
}
