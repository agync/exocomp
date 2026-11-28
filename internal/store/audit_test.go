package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestMigration0046UpgradesFrom45 pins a database at user_version 45, verifies
// audit_log does not yet exist, opens with the current binary, verifies the
// schema upgrades to >= 46, and exercises CRUD plus the append-only trigger.
func TestMigration0046UpgradesFrom45(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	dbPath := filepath.Join(t.TempDir(), "exocomp.db")
	pinAtMigrations(t, dbPath, 45)

	raw, err := sql.Open("sqlite", dsn(dbPath))
	if err != nil {
		t.Fatalf("open raw db: %v", err)
	}
	var count int
	err = raw.QueryRowContext(ctx,
		`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'audit_log'`).Scan(&count)
	if err != nil {
		t.Fatalf("probe pre-migration schema: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw db: %v", err)
	}
	if count != 0 {
		t.Fatalf("audit_log table exists at user_version 45, want it introduced by 0046")
	}

	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open at v45 for upgrade: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	version, err := s.SchemaVersion(ctx)
	if err != nil {
		t.Fatalf("schema version: %v", err)
	}
	if version < 46 {
		t.Fatalf("schema version = %d after open, want >= 46", version)
	}

	t0 := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	entry, err := s.AppendAudit(ctx, AuditEntry{
		Ts:           t0,
		ActorKind:    "token",
		ActorName:    "op",
		Face:         "api",
		Action:       "create",
		ResourceKind: "source",
		ResourceName: "infra",
		SummaryJSON:  `{"kind":"path"}`,
	})
	if err != nil {
		t.Fatalf("append audit on migrated schema: %v", err)
	}
	if entry.ID == 0 {
		t.Fatal("expected non-zero audit entry ID")
	}

	rows, err := s.ListAudit(ctx, AuditFilter{})
	if err != nil {
		t.Fatalf("list audit: %v", err)
	}
	if len(rows) != 1 || rows[0].ResourceName != "infra" {
		t.Fatalf("list = %+v, want the one created audit row", rows)
	}

	if _, err := s.db.ExecContext(ctx, `UPDATE audit_log SET action = 'tampered' WHERE id = ?`, entry.ID); err == nil {
		t.Fatal("UPDATE audit_log succeeded, want BEFORE UPDATE trigger refusal")
	} else if !strings.Contains(err.Error(), "audit_log is append-only") {
		t.Fatalf("UPDATE audit_log err = %v, want 'audit_log is append-only'", err)
	}

	pruned, err := s.PruneAudit(ctx, t0.Add(time.Minute))
	if err != nil {
		t.Fatalf("prune audit: %v", err)
	}
	if pruned != 1 {
		t.Fatalf("pruned = %d, want 1", pruned)
	}
}

func TestAuditAppendListFilter(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)

	if _, err := s.AppendAudit(ctx, AuditEntry{ResourceKind: "secret"}); !errors.Is(err, ErrValidation) {
		t.Fatalf("empty action err = %v, want ErrValidation", err)
	}
	if _, err := s.AppendAudit(ctx, AuditEntry{Action: "create"}); !errors.Is(err, ErrValidation) {
		t.Fatalf("empty resource_kind err = %v, want ErrValidation", err)
	}

	base := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	seed := []AuditEntry{
		{Ts: base, ActorKind: "token", ActorName: "op", Face: "api", Action: "create", ResourceKind: "secret", ResourceName: "k1", SummaryJSON: `{"bytes":12}`},
		{Ts: base.Add(1 * time.Minute), ActorKind: "token", ActorName: "op", Face: "api", Action: "delete", ResourceKind: "secret", ResourceName: "k1"},
		{Ts: base.Add(2 * time.Minute), ActorKind: "local", ActorName: "", Face: "cli", Action: "create", ResourceKind: "token", ResourceName: "ci", SummaryJSON: `{"scope":"operator"}`},
		{Ts: base.Add(3 * time.Minute), ActorKind: "token", ActorName: "op", Face: "api", Action: "create", ResourceKind: "source", ResourceName: "infra", SummaryJSON: `{"kind":"path"}`},
	}
	for _, e := range seed {
		if _, err := s.AppendAudit(ctx, e); err != nil {
			t.Fatalf("AppendAudit(%+v): %v", e, err)
		}
	}

	// Default listing is newest first.
	all, err := s.ListAudit(ctx, AuditFilter{})
	if err != nil {
		t.Fatalf("ListAudit(all): %v", err)
	}
	if len(all) != 4 {
		t.Fatalf("len(all) = %d, want 4", len(all))
	}
	if all[0].ResourceKind != "source" || all[3].ResourceKind != "secret" {
		t.Fatalf("unexpected ordering: first=%+v last=%+v", all[0], all[3])
	}
	if all[2].SummaryJSON != "" {
		t.Fatalf("empty summary stored as %q, want empty", all[2].SummaryJSON)
	}

	// Action + ResourceKind filter.
	got, err := s.ListAudit(ctx, AuditFilter{Action: "create", ResourceKind: "secret"})
	if err != nil {
		t.Fatalf("ListAudit(action+resource): %v", err)
	}
	if len(got) != 1 || got[0].ResourceName != "k1" {
		t.Fatalf("filtered = %+v, want secret/k1 create", got)
	}

	// Since + Until inclusive window.
	win, err := s.ListAudit(ctx, AuditFilter{
		Since: base.Add(1 * time.Minute),
		Until: base.Add(2 * time.Minute),
	})
	if err != nil {
		t.Fatalf("ListAudit(window): %v", err)
	}
	if len(win) != 2 || win[0].ResourceKind != "token" || win[1].ResourceKind != "secret" {
		t.Fatalf("window = %+v, want token then secret", win)
	}

	// Limit.
	lim, err := s.ListAudit(ctx, AuditFilter{Limit: 2})
	if err != nil {
		t.Fatalf("ListAudit(limit): %v", err)
	}
	if len(lim) != 2 || lim[0].ResourceKind != "source" || lim[1].ResourceKind != "token" {
		t.Fatalf("limit = %+v, want newest 2", lim)
	}
}

func TestAuditPruneRetention(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)

	cutoff := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	entries := []AuditEntry{
		{Ts: cutoff.Add(-48 * time.Hour), Action: "create", ResourceKind: "secret", ResourceName: "old-1"},
		{Ts: cutoff.Add(-time.Millisecond), Action: "delete", ResourceKind: "secret", ResourceName: "old-2"},
		{Ts: cutoff, Action: "create", ResourceKind: "source", ResourceName: "at-cutoff"},
		{Ts: cutoff.Add(time.Hour), Action: "create", ResourceKind: "source", ResourceName: "recent"},
	}
	for _, e := range entries {
		if _, err := s.AppendAudit(ctx, e); err != nil {
			t.Fatalf("AppendAudit: %v", err)
		}
	}

	pruned, err := s.PruneAudit(ctx, cutoff)
	if err != nil {
		t.Fatalf("PruneAudit: %v", err)
	}
	if pruned != 2 {
		t.Fatalf("pruned = %d, want 2", pruned)
	}

	kept, err := s.ListAudit(ctx, AuditFilter{})
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	if len(kept) != 2 || kept[0].ResourceName != "recent" || kept[1].ResourceName != "at-cutoff" {
		t.Fatalf("kept = %+v, want recent and at-cutoff", kept)
	}
}

func TestAuditKeysetPagination(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)

	ts0 := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	ts1 := ts0.Add(time.Minute)
	seed := []AuditEntry{
		{Ts: ts0, Action: "create", ResourceKind: "secret", ResourceName: "r1"},
		{Ts: ts0, Action: "create", ResourceKind: "secret", ResourceName: "r2"},
		{Ts: ts1, Action: "create", ResourceKind: "secret", ResourceName: "r3"},
		{Ts: ts1, Action: "create", ResourceKind: "secret", ResourceName: "r4"},
		{Ts: ts1, Action: "create", ResourceKind: "secret", ResourceName: "r5"},
	}
	for _, e := range seed {
		if _, err := s.AppendAudit(ctx, e); err != nil {
			t.Fatalf("AppendAudit: %v", err)
		}
	}

	var got []string
	var beforeTs time.Time
	var beforeID int64
	for {
		page, err := s.ListAudit(ctx, AuditFilter{BeforeTs: beforeTs, BeforeID: beforeID, Limit: 2})
		if err != nil {
			t.Fatalf("ListAudit(page): %v", err)
		}
		for _, e := range page {
			got = append(got, e.ResourceName)
		}
		if len(page) < 2 {
			break
		}
		last := page[len(page)-1]
		beforeTs, beforeID = last.Ts, last.ID
	}

	want := []string{"r5", "r4", "r3", "r2", "r1"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("paginated names = %v, want %v", got, want)
	}
}
