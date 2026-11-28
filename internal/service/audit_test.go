package service_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"exocomp.dev/exocomp/internal/service"
	"exocomp.dev/exocomp/internal/store"
)

func TestRecordAuditNormalizesActorAndPersistsSummary(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	svc := service.New(st, t.TempDir(), func() time.Time { return now })

	if err := svc.RecordAudit(ctx, service.AuditInput{
		Actor:        service.Actor{Kind: service.ActorKindToken, Name: "op"},
		Action:       "create",
		ResourceKind: "secret",
		ResourceName: "team/api",
		Summary:      map[string]any{"kind": "generic", "bytes": 6},
	}); err != nil {
		t.Fatalf("RecordAudit(token): %v", err)
	}

	if err := svc.RecordAudit(ctx, service.AuditInput{
		Actor:        service.Actor{Kind: service.ActorKindLocal, Face: "cli"},
		Action:       "revoke",
		ResourceKind: "token",
		ResourceName: "old-laptop",
	}); err != nil {
		t.Fatalf("RecordAudit(local): %v", err)
	}

	if err := svc.RecordAudit(ctx, service.AuditInput{
		Action:       "rotate",
		ResourceKind: "token",
		ResourceName: "ci",
		Summary:      map[string]any{"scope": "operator", "prefix": "abcd12"},
	}); err != nil {
		t.Fatalf("RecordAudit(zero actor): %v", err)
	}

	rows, err := st.ListAudit(ctx, store.AuditFilter{})
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("len(rows) = %d, want 3", len(rows))
	}

	// Ordered newest first (id DESC when timestamps match).
	zeroRow := rows[0]
	if zeroRow.ActorKind != service.ActorKindLocal || zeroRow.Face != "cli" || zeroRow.Action != "rotate" {
		t.Errorf("zero actor row = %+v, want local/cli rotate", zeroRow)
	}
	localRow := rows[1]
	if localRow.ActorKind != service.ActorKindLocal || localRow.Face != "cli" || localRow.SummaryJSON != "" {
		t.Errorf("local row = %+v, want local/cli with empty summary", localRow)
	}
	tokenRow := rows[2]
	if tokenRow.ActorKind != service.ActorKindToken || tokenRow.ActorName != "op" || tokenRow.Face != "api" {
		t.Errorf("token row = %+v, want token op via api", tokenRow)
	}
	if !strings.Contains(tokenRow.SummaryJSON, `"bytes":6`) || !strings.Contains(tokenRow.SummaryJSON, `"kind":"generic"`) {
		t.Errorf("token row summary = %q, want bytes and kind", tokenRow.SummaryJSON)
	}
	if !tokenRow.Ts.Equal(now) {
		t.Errorf("token row ts = %v, want %v", tokenRow.Ts, now)
	}
}

func TestRecordAuditRejectsSensitiveSummaryFields(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	svc := service.New(st, t.TempDir(), fixedClock())

	for _, key := range []string{"value", "token", "private_key", "ciphertext", "nonce", "aad", "hash", "password", "allowed_signers", "argv"} {
		err := svc.RecordAudit(ctx, service.AuditInput{
			Action:       "create",
			ResourceKind: "secret",
			ResourceName: "k",
			Summary:      map[string]any{key: "sensitive"},
		})
		if err == nil {
			t.Errorf("RecordAudit accepted banned summary key %q", key)
		}
	}

	if err := svc.RecordAudit(ctx, service.AuditInput{
		Action:       "create",
		ResourceKind: "token",
		ResourceName: "ci",
		Summary:      map[string]any{"note": "exo_1_supersecrettokenpayload"},
	}); err == nil {
		t.Error("RecordAudit accepted a token-shaped secret string in summary")
	}

	if err := svc.RecordAudit(ctx, service.AuditInput{
		Action:       "create",
		ResourceKind: "source",
		ResourceName: "git",
		Summary:      map[string]any{"note": "-----BEGIN OPENSSH PRIVATE KEY-----"},
	}); err == nil {
		t.Error("RecordAudit accepted a PEM key block in summary")
	}

	type secretBox struct {
		Secret string `json:"secret"`
	}
	for _, bad := range []any{
		[]byte("raw-secret"),
		secretBox{Secret: "exo_1_supersecrettokenpayload"},
		map[string]string{"token": "leak"},
		[]map[string]any{{"ok": true}},
	} {
		if err := svc.RecordAudit(ctx, service.AuditInput{
			Action:       "create",
			ResourceKind: "secret",
			ResourceName: "k",
			Summary:      map[string]any{"meta": bad},
		}); err == nil {
			t.Errorf("RecordAudit accepted disallowed summary type %T", bad)
		}
	}

	rows, err := st.ListAudit(ctx, store.AuditFilter{})
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("rejected audit calls still wrote %d row(s)", len(rows))
	}
}
