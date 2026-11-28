package wire_test

import (
	"strings"
	"testing"

	"exocomp.dev/exocomp/internal/store"
	"exocomp.dev/exocomp/internal/wire"
)

func TestAuditListEmpty(t *testing.T) {
	got, err := wire.MarshalSuccess(wire.KindAuditList, wire.NewAuditList(nil))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"schema_version":1,"kind":"audit.list","data":[]}` + "\n"
	if string(got) != want {
		t.Fatalf("empty audit list bytes drift:\n got: %s\nwant: %s", got, want)
	}
}

func TestAuditListGolden(t *testing.T) {
	rows := []store.AuditEntry{
		{
			ID:           11,
			Ts:           at("2026-11-28T12:00:00Z"),
			ActorKind:    "token",
			ActorName:    "op",
			Face:         "api",
			Action:       "create",
			ResourceKind: "secret",
			ResourceName: "team/api",
			SummaryJSON:  `{ "bytes" : 6 , "kind" : "generic" }`,
		},
		{
			ID:           10,
			Ts:           at("2026-11-28T11:59:00Z"),
			ActorKind:    "local",
			Face:         "cli",
			Action:       "revoke",
			ResourceKind: "token",
			ResourceName: "old",
		},
	}

	got, err := wire.MarshalSuccess(wire.KindAuditList, wire.NewAuditList(rows))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"schema_version":1,"kind":"audit.list","data":[{"id":11,"ts":"2026-11-28T12:00:00Z","actor_kind":"token","actor_name":"op","face":"api","action":"create","resource_kind":"secret","resource_name":"team/api","summary":{"bytes":6,"kind":"generic"}},{"id":10,"ts":"2026-11-28T11:59:00Z","actor_kind":"local","face":"cli","action":"revoke","resource_kind":"token","resource_name":"old"}]}` + "\n"
	if string(got) != want {
		t.Fatalf("audit list bytes drift:\n got: %s\nwant: %s", got, want)
	}
	if strings.Contains(string(got), "summary\":null") {
		t.Fatalf("empty summary should omit field: %s", got)
	}
}
