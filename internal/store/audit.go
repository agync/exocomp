package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// AuditEntry is one append-only control-plane audit row recording who mutated
// configuration or credentials, over which face, and values-free metadata.
type AuditEntry struct {
	ID           int64
	Ts           time.Time
	ActorKind    string
	ActorName    string
	Face         string
	Action       string
	ResourceKind string
	ResourceName string
	SummaryJSON  string
}

// AuditFilter narrows ListAudit. Zero fields match everything; Limit <= 0
// returns all matching rows. When BeforeID > 0, rows strictly older than
// (BeforeTs, BeforeID) under newest-first ordering are returned.
type AuditFilter struct {
	Since        time.Time
	Until        time.Time
	Action       string
	ResourceKind string
	BeforeTs     time.Time
	BeforeID     int64
	Limit        int
}

const auditColumns = `id, ts, actor_kind, actor_name, face, action, resource_kind, resource_name, summary_json`

// AppendAudit inserts an audit_log row. Action and ResourceKind are mandatory;
// Ts defaults to the current UTC instant when zero.
func (s *Store) AppendAudit(ctx context.Context, e AuditEntry) (AuditEntry, error) {
	if strings.TrimSpace(e.Action) == "" {
		return AuditEntry{}, fmt.Errorf("%w: audit action is required", ErrValidation)
	}
	if strings.TrimSpace(e.ResourceKind) == "" {
		return AuditEntry{}, fmt.Errorf("%w: audit resource_kind is required", ErrValidation)
	}
	if e.Ts.IsZero() {
		e.Ts = time.Now().UTC()
	} else {
		e.Ts = e.Ts.UTC()
	}

	res, err := s.db.ExecContext(ctx, `
		INSERT INTO audit_log (ts, actor_kind, actor_name, face, action, resource_kind, resource_name, summary_json)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		e.Ts.UnixMilli(), e.ActorKind, e.ActorName, e.Face, e.Action, e.ResourceKind, e.ResourceName, nullStr(e.SummaryJSON))
	if err != nil {
		return AuditEntry{}, wrap("append audit", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return AuditEntry{}, wrap("append audit", err)
	}
	e.ID = id
	return e, nil
}

// ListAudit returns audit_log rows newest first matching f.
func (s *Store) ListAudit(ctx context.Context, f AuditFilter) ([]AuditEntry, error) {
	query := `SELECT ` + auditColumns + ` FROM audit_log`
	var where []string
	var args []any

	if !f.Since.IsZero() {
		where = append(where, "ts >= ?")
		args = append(args, f.Since.UTC().UnixMilli())
	}
	if !f.Until.IsZero() {
		where = append(where, "ts <= ?")
		args = append(args, f.Until.UTC().UnixMilli())
	}
	if f.Action != "" {
		where = append(where, "action = ?")
		args = append(args, f.Action)
	}
	if f.ResourceKind != "" {
		where = append(where, "resource_kind = ?")
		args = append(args, f.ResourceKind)
	}
	if f.BeforeID > 0 {
		if !f.BeforeTs.IsZero() {
			beforeMs := f.BeforeTs.UTC().UnixMilli()
			where = append(where,
				"(ts < COALESCE((SELECT ts FROM audit_log WHERE id = ?), ?) OR (ts = COALESCE((SELECT ts FROM audit_log WHERE id = ?), ?) AND id < ?))")
			args = append(args, f.BeforeID, beforeMs, f.BeforeID, beforeMs, f.BeforeID)
		} else {
			where = append(where,
				"(ts < (SELECT ts FROM audit_log WHERE id = ?) OR (ts = (SELECT ts FROM audit_log WHERE id = ?) AND id < ?))")
			args = append(args, f.BeforeID, f.BeforeID, f.BeforeID)
		}
	}
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY ts DESC, id DESC"
	if f.Limit > 0 {
		query += " LIMIT ?"
		args = append(args, f.Limit)
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, wrap("list audit", err)
	}
	defer func() { _ = rows.Close() }()

	var out []AuditEntry
	for rows.Next() {
		e, err := scanAuditEntry(rows)
		if err != nil {
			return nil, wrap("list audit", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, wrap("list audit", err)
	}
	return out, nil
}

// PruneAudit deletes audit_log rows strictly older than before and returns the
// number of deleted rows.
func (s *Store) PruneAudit(ctx context.Context, before time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM audit_log WHERE ts < ?`, before.UTC().UnixMilli())
	if err != nil {
		return 0, wrap("prune audit", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, wrap("prune audit", err)
	}
	return n, nil
}

func scanAuditEntry(row rowScanner) (AuditEntry, error) {
	var (
		e   AuditEntry
		ts  int64
		sum sql.NullString
	)
	if err := row.Scan(&e.ID, &ts, &e.ActorKind, &e.ActorName, &e.Face,
		&e.Action, &e.ResourceKind, &e.ResourceName, &sum); err != nil {
		return AuditEntry{}, err
	}
	e.Ts = time.UnixMilli(ts).UTC()
	if sum.Valid {
		e.SummaryJSON = sum.String
	}
	return e, nil
}
