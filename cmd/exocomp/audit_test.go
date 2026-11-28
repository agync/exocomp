package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"exocomp.dev/exocomp/internal/store"
	"exocomp.dev/exocomp/internal/wire"
)

func TestTokenAuditRecordsNewRotateRevoke(t *testing.T) {
	dir := initForToken(t)
	ctx := context.Background()

	outNew, _, err := runToken(t, "new", "laptop", "--scope", "operator", "--qr=false")
	if err != nil {
		t.Fatalf("token new: %v", err)
	}
	outRot, _, err := runToken(t, "rotate", "laptop")
	if err != nil {
		t.Fatalf("token rotate: %v", err)
	}
	if _, _, err := runToken(t, "revoke", "laptop"); err != nil {
		t.Fatalf("token revoke: %v", err)
	}

	st, err := store.Open(filepath.Join(dir, "exocomp.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	rows, err := st.ListAudit(ctx, store.AuditFilter{ResourceKind: "token"})
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("token audit rows = %d, want 3 (%+v)", len(rows), rows)
	}
	// Newest first: revoke, rotate, create.
	wantActions := []string{"revoke", "rotate", "create"}
	for i, wantAction := range wantActions {
		r := rows[i]
		if r.Action != wantAction || r.ResourceKind != "token" || r.ResourceName != "laptop" {
			t.Errorf("row %d = %+v, want action=%s token/laptop", i, r, wantAction)
		}
		if r.ActorKind != "local" || r.Face != "cli" {
			t.Errorf("row %d actor = (%q,%q,%q), want local/''/cli", i, r.ActorKind, r.ActorName, r.Face)
		}
		if strings.Contains(r.SummaryJSON, "exo_") {
			t.Fatalf("row %d summary leaked full token: %s", i, r.SummaryJSON)
		}
	}

	// Ensure neither minted plaintext token leaked into any audit column.
	for _, line := range append(strings.Split(outNew, "\n"), strings.Split(outRot, "\n")...) {
		tok := strings.TrimSpace(line)
		if strings.HasPrefix(tok, "exo_") {
			for _, r := range rows {
				raw, err := json.Marshal(r)
				if err != nil {
					t.Fatalf("json.Marshal audit row: %v", err)
				}
				if strings.Contains(string(raw), tok) {
					t.Fatalf("audit row leaked minted token %q: %s", tok, raw)
				}
			}
		}
	}
}

func TestAuditListLocalAndRemote(t *testing.T) {
	d := startTestDaemon(t)
	d.pin(t, "box", store.ScopeReadonly, true)
	t.Setenv(remoteEnv, "")
	ctx := context.Background()

	now := time.Now().UTC().Truncate(time.Second)
	seed := []store.AuditEntry{
		{Ts: now.Add(-2 * time.Hour), ActorKind: "local", Face: "cli", Action: "create", ResourceKind: "token", ResourceName: "old"},
		{Ts: now.Add(-15 * time.Minute), ActorKind: "token", ActorName: "op", Face: "api", Action: "create", ResourceKind: "secret", ResourceName: "k1", SummaryJSON: `{"bytes":6}`},
		{Ts: now.Add(-5 * time.Minute), ActorKind: "token", ActorName: "op", Face: "api", Action: "delete", ResourceKind: "source", ResourceName: "infra"},
	}
	for _, e := range seed {
		if _, err := d.st.AppendAudit(ctx, e); err != nil {
			t.Fatalf("AppendAudit: %v", err)
		}
	}

	// Remote JSON matches daemon's KindAuditList projection.
	out, _, err := runRoot(t, []string{"--remote", "box", "audit", "list", "--since", "30m", "--resource", "secret", "--output", "json"})
	if err != nil {
		t.Fatalf("remote audit list json: %v", err)
	}
	var env struct {
		SchemaVersion int                   `json:"schema_version"`
		Kind          string                `json:"kind"`
		Data          []wire.AuditEntryView `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("unmarshal remote audit json: %v (%s)", err, out)
	}
	if env.SchemaVersion != wire.SchemaVersion || env.Kind != wire.KindAuditList {
		t.Fatalf("unexpected envelope: %+v", env)
	}
	if len(env.Data) != 1 || env.Data[0].ResourceName != "k1" {
		t.Fatalf("remote filtered data = %+v, want secret/k1", env.Data)
	}

	// Remote text mode renders table.
	textOut, _, err := runRoot(t, []string{"--remote", "box", "audit", "list"})
	if err != nil {
		t.Fatalf("remote audit list text: %v", err)
	}
	for _, want := range []string{"ACTOR", "FACE", "ACTION", "RESOURCE", "secret/k1", "source/infra"} {
		if !strings.Contains(textOut, want) {
			t.Errorf("remote text output missing %q:\n%s", want, textOut)
		}
	}

	// Local mode on local store.
	localDir := initForToken(t)
	lst, err := store.Open(filepath.Join(localDir, "exocomp.db"))
	if err != nil {
		t.Fatalf("open local store: %v", err)
	}
	_, err = lst.AppendAudit(ctx, store.AuditEntry{
		Ts: now, ActorKind: "local", Face: "cli", Action: "create", ResourceKind: "token", ResourceName: "local-tok",
	})
	_ = lst.Close()
	if err != nil {
		t.Fatalf("AppendAudit local: %v", err)
	}
	localJSON, _, err := runRoot(t, []string{"--local", "audit", "list", "--output", "json"})
	if err != nil {
		t.Fatalf("local audit list json: %v", err)
	}
	if !strings.Contains(localJSON, `"kind":"audit.list"`) || !strings.Contains(localJSON, `"resource_name":"local-tok"`) {
		t.Fatalf("local audit list json = %s", localJSON)
	}
}

func TestAuditExportJSONLLocalAndRemote(t *testing.T) {
	d := startTestDaemon(t)
	d.pin(t, "box", store.ScopeReadonly, true)
	t.Setenv(remoteEnv, "")
	ctx := context.Background()

	now := time.Now().UTC().Truncate(time.Second)
	for _, e := range []store.AuditEntry{
		{Ts: now.Add(-10 * time.Minute), ActorKind: "token", ActorName: "op", Face: "api", Action: "create", ResourceKind: "secret", ResourceName: "s1", SummaryJSON: `{"bytes":4}`},
		{Ts: now.Add(-5 * time.Minute), ActorKind: "token", ActorName: "op", Face: "api", Action: "create", ResourceKind: "source", ResourceName: "src1"},
	} {
		if _, err := d.st.AppendAudit(ctx, e); err != nil {
			t.Fatalf("AppendAudit: %v", err)
		}
	}

	// Remote JSONL export.
	out, _, err := runRoot(t, []string{"--remote", "box", "audit", "export", "--format", "jsonl", "--limit", "0"})
	if err != nil {
		t.Fatalf("remote audit export: %v", err)
	}
	var decoded []wire.AuditEntryView
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		var v wire.AuditEntryView
		if err := json.Unmarshal(sc.Bytes(), &v); err != nil {
			t.Fatalf("invalid jsonl line %q: %v", sc.Text(), err)
		}
		decoded = append(decoded, v)
	}
	if len(decoded) != 2 || decoded[0].ResourceName != "src1" || decoded[1].ResourceName != "s1" {
		t.Fatalf("remote jsonl decoded = %+v, want [src1, s1]", decoded)
	}

	// Local JSONL export with filter.
	localDir := initForToken(t)
	lst, err := store.Open(filepath.Join(localDir, "exocomp.db"))
	if err != nil {
		t.Fatalf("open local store: %v", err)
	}
	_, _ = lst.AppendAudit(ctx, store.AuditEntry{Ts: now, ActorKind: "local", Face: "cli", Action: "create", ResourceKind: "token", ResourceName: "t1"})
	_, _ = lst.AppendAudit(ctx, store.AuditEntry{Ts: now, ActorKind: "local", Face: "cli", Action: "revoke", ResourceKind: "token", ResourceName: "t1"})
	_ = lst.Close()

	localOut, _, err := runRoot(t, []string{"--local", "audit", "export", "--format", "jsonl", "--action", "revoke"})
	if err != nil {
		t.Fatalf("local audit export: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(localOut), "\n")
	if len(lines) != 1 || !strings.Contains(lines[0], `"action":"revoke"`) {
		t.Fatalf("local jsonl = %q, want 1 revoke line", localOut)
	}

	// Unsupported format rejected.
	if _, _, err := runRoot(t, []string{"--local", "audit", "export", "--format", "csv"}); err == nil {
		t.Fatal("expected error for unsupported export format")
	}
}

func TestAuditRetentionServe(t *testing.T) {
	if got := defaultServeOptions().auditRetention; got != 90*24*time.Hour {
		t.Fatalf("default auditRetention = %v, want 90d", got)
	}

	// Negative --audit-retention rejected at startup before touching store.
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	opts := defaultServeOptions()
	opts.auditRetention = -time.Second
	if err := runServe(ctx, io.Discard, io.Discard, opts); err == nil || !strings.Contains(err.Error(), "--audit-retention") {
		t.Fatalf("negative retention err = %v, want --audit-retention refusal", err)
	}

	// Retention pruning deletes old rows and keeps recent ones; 0 disables pruning.
	st, err := store.Open(filepath.Join(t.TempDir(), "exocomp.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	_, err = st.AppendAudit(context.Background(), store.AuditEntry{
		Ts: now.Add(-91 * 24 * time.Hour), Action: "create", ResourceKind: "token", ResourceName: "stale",
	})
	if err != nil {
		t.Fatalf("AppendAudit(stale): %v", err)
	}
	_, err = st.AppendAudit(context.Background(), store.AuditEntry{
		Ts: now.Add(-10 * 24 * time.Hour), Action: "create", ResourceKind: "token", ResourceName: "recent",
	})
	if err != nil {
		t.Fatalf("AppendAudit(recent): %v", err)
	}

	// 0 disables pruning.
	pruned, err := pruneAuditLog(context.Background(), st, 0, now, io.Discard, io.Discard)
	if err != nil || pruned != 0 {
		t.Fatalf("pruneAuditLog(0) = (%d, %v), want (0, nil)", pruned, err)
	}

	// 90d retention prunes only the 91d row.
	pruned, err = pruneAuditLog(context.Background(), st, 90*24*time.Hour, now, io.Discard, io.Discard)
	if err != nil || pruned != 1 {
		t.Fatalf("pruneAuditLog(90d) = (%d, %v), want (1, nil)", pruned, err)
	}
	kept, err := st.ListAudit(context.Background(), store.AuditFilter{})
	if err != nil || len(kept) != 1 || kept[0].ResourceName != "recent" {
		t.Fatalf("kept = %+v (%v), want [recent]", kept, err)
	}

	// Periodic sweep loop prunes aged rows on its cadence while leaving recent rows intact.
	if _, err := st.AppendAudit(context.Background(), store.AuditEntry{
		Ts: time.Now().UTC().Add(-91 * 24 * time.Hour), Action: "create", ResourceKind: "token", ResourceName: "aged-loop",
	}); err != nil {
		t.Fatalf("AppendAudit(aged-loop): %v", err)
	}
	sweepCtx, cancelSweep := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		sweepAuditRetention(sweepCtx, st, 90*24*time.Hour, 5*time.Millisecond, io.Discard, io.Discard)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		rows, err := st.ListAudit(context.Background(), store.AuditFilter{})
		if err == nil && len(rows) == 1 && rows[0].ResourceName == "recent" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancelSweep()
	<-done
	rows, err := st.ListAudit(context.Background(), store.AuditFilter{})
	if err != nil || len(rows) != 1 || rows[0].ResourceName != "recent" {
		t.Fatalf("after sweep loop = %+v (%v), want [recent]", rows, err)
	}
}

func TestAuditListEscapesControlCharactersInTable(t *testing.T) {
	dir := initForToken(t)
	ctx := context.Background()
	st, err := store.Open(filepath.Join(dir, "exocomp.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if _, err := st.AppendAudit(ctx, store.AuditEntry{
		Ts:           time.Now().UTC(),
		ActorKind:    "token",
		ActorName:    "op\tbad\nactor",
		Face:         "api",
		Action:       "create",
		ResourceKind: "token",
		ResourceName: "row\ninject\there",
	}); err != nil {
		t.Fatalf("AppendAudit: %v", err)
	}
	_ = st.Close()

	out, _, err := runRoot(t, []string{"--local", "audit", "list"})
	if err != nil {
		t.Fatalf("local audit list: %v", err)
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected header + 1 escaped row, got %d lines:\n%s", len(lines), out)
	}
	if !strings.Contains(lines[1], `op\tbad\nactor`) || !strings.Contains(lines[1], `token/row\ninject\there`) {
		t.Fatalf("expected escaped control characters in row, got:\n%s", lines[1])
	}
}

func TestServeAuditRetentionCLIFlagWiring(t *testing.T) {
	if testing.Short() {
		t.Skip("integration")
	}
	dir := initForSource(t)
	t.Setenv("XDG_DATA_HOME", filepath.Dir(dir))
	t.Setenv(sandboxTierEnv, "disabled")

	st, err := store.Open(filepath.Join(dir, "exocomp.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	now := time.Now().UTC()
	if _, err := st.AppendAudit(context.Background(), store.AuditEntry{
		Ts: now.Add(-2 * time.Hour), Action: "create", ResourceKind: "token", ResourceName: "stale",
	}); err != nil {
		t.Fatalf("AppendAudit(stale): %v", err)
	}
	if _, err := st.AppendAudit(context.Background(), store.AuditEntry{
		Ts: now.Add(-10 * time.Minute), Action: "create", ResourceKind: "token", ResourceName: "fresh",
	}); err != nil {
		t.Fatalf("AppendAudit(fresh): %v", err)
	}
	_ = st.Close()

	var outBuf syncBuffer
	cmd := newRootCmd()
	cmd.SetOut(&outBuf)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"serve", "--port", "0", "--reload-interval", "0", "--audit-retention", "1h"})

	serveCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- cmd.ExecuteContext(serveCtx)
	}()

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(outBuf.String(), "state backend listening on http://") {
			break
		}
		select {
		case err := <-errCh:
			t.Fatalf("serve exited early: %v (out=%s)", err, outBuf.String())
		default:
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(outBuf.String(), "state backend listening on http://") {
		cancel()
		t.Fatalf("timed out waiting for serve readiness; out=%s", outBuf.String())
	}
	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("serve returned error: %v", err)
	}

	st, err = store.Open(filepath.Join(dir, "exocomp.db"))
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer func() { _ = st.Close() }()
	kept, err := st.ListAudit(context.Background(), store.AuditFilter{})
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	if len(kept) != 1 || kept[0].ResourceName != "fresh" {
		t.Fatalf("kept after serve --audit-retention 1h = %+v, want [fresh]", kept)
	}
}
