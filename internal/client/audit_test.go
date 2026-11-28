package client

import (
	"context"
	"net/http"
	"reflect"
	"testing"
	"time"

	"exocomp.dev/exocomp/internal/wire"
)

func TestListAllAuditPaginatesWithCursor(t *testing.T) {
	t0 := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	tsPlus := t0.Add(time.Minute).Format(time.RFC3339)
	tsBase := t0.Format(time.RFC3339)
	tsMinus := t0.Add(-time.Minute).Format(time.RFC3339)
	all := []wire.AuditEntryView{
		{ID: 5, Ts: tsPlus, Action: "create", ResourceKind: "secret", ResourceName: "s5"},
		{ID: 4, Ts: tsPlus, Action: "create", ResourceKind: "secret", ResourceName: "s4"},
		{ID: 3, Ts: tsBase, Action: "create", ResourceKind: "secret", ResourceName: "s3"},
		{ID: 2, Ts: tsBase, Action: "create", ResourceKind: "secret", ResourceName: "s2"},
		{ID: 1, Ts: tsMinus, Action: "create", ResourceKind: "secret", ResourceName: "s1"},
	}

	var seenCursors []string
	srv, fp := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("limit") != "2" {
			t.Fatalf("limit = %q, want 2", q.Get("limit"))
		}
		c := q.Get("cursor")
		seenCursors = append(seenCursors, c)
		start := len(seenCursors) - 1
		lo := start * 2
		hi := lo + 2
		if hi > len(all) {
			hi = len(all)
		}
		writeEnvelope(t, w, wire.KindAuditList, all[lo:hi])
	}))

	cli := newTestClient(t, srv, fp)
	got, err := cli.listAllAuditPaged(context.Background(), AuditFilter{ResourceKind: "secret"}, 2)
	if err != nil {
		t.Fatalf("listAllAuditPaged: %v", err)
	}
	if !reflect.DeepEqual(got, all) {
		t.Fatalf("got %+v, want %+v", got, all)
	}
	wantCursors := []string{
		"",
		"1795867260000:4",
		"1795867200000:2",
	}
	if !reflect.DeepEqual(seenCursors, wantCursors) {
		t.Fatalf("cursors = %v, want %v", seenCursors, wantCursors)
	}
}
