package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"exocomp.dev/exocomp/internal/deps"
	"exocomp.dev/exocomp/internal/store"
	"exocomp.dev/exocomp/internal/wire"
)

func TestAPIAuditAuthAndEmpty(t *testing.T) {
	h := newHarness(t)
	ts := httptest.NewServer(h.server.Handler())
	defer ts.Close()
	ro := h.mint(t, "ro", "readonly")

	// Unauthenticated -> 401 wire error envelope.
	code, _, body := bearerGet(t, ts.URL, "/api/v1/audit", "")
	if code != http.StatusUnauthorized {
		t.Fatalf("unauth GET /api/v1/audit = %d, want 401 (%s)", code, body)
	}
	if kind, ecode, _ := decodeEnvelope(t, body); kind != wire.KindError || ecode != wire.CodeUnauthenticated {
		t.Fatalf("unauth envelope = %s", body)
	}

	// Readonly -> 200 empty data:[].
	code, _, body = bearerGet(t, ts.URL, "/api/v1/audit", ro)
	if code != http.StatusOK {
		t.Fatalf("readonly GET /api/v1/audit = %d, want 200 (%s)", code, body)
	}
	kind, _, data := decodeEnvelope(t, body)
	if kind != wire.KindAuditList || strings.TrimSpace(string(data)) != "[]" {
		t.Fatalf("empty audit = kind=%q data=%s, want audit.list []", kind, data)
	}

	// Write method -> 405.
	code, _, _ = bearerPost(t, ts.URL, "/api/v1/audit", ro, "{}", nil)
	if code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /api/v1/audit = %d, want 405", code)
	}
}

func TestAPIAuditFiltersAndBytesMatchCLI(t *testing.T) {
	h := newHarness(t)
	ts := httptest.NewServer(h.server.Handler())
	defer ts.Close()
	ro := h.mint(t, "ro", "readonly")
	ctx := context.Background()

	now := h.server.now().UTC()
	seed := []store.AuditEntry{
		{Ts: now.Add(-2 * time.Hour), ActorKind: "token", ActorName: "op", Face: "api", Action: "create", ResourceKind: "secret", ResourceName: "old", SummaryJSON: `{"bytes":3}`},
		{Ts: now.Add(-30 * time.Minute), ActorKind: "token", ActorName: "op", Face: "api", Action: "create", ResourceKind: "source", ResourceName: "infra", SummaryJSON: `{"kind":"path"}`},
		{Ts: now.Add(-10 * time.Minute), ActorKind: "local", Face: "cli", Action: "revoke", ResourceKind: "token", ResourceName: "ci"},
	}
	for _, e := range seed {
		if _, err := h.store.AppendAudit(ctx, e); err != nil {
			t.Fatalf("AppendAudit: %v", err)
		}
	}

	// Bytes match CLI projection on full list.
	rows, err := h.store.ListAudit(ctx, store.AuditFilter{Limit: 50})
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	want, err := wire.MarshalSuccess(wire.KindAuditList, wire.NewAuditList(rows))
	if err != nil {
		t.Fatalf("MarshalSuccess: %v", err)
	}
	code, _, body := bearerGet(t, ts.URL, "/api/v1/audit", ro)
	if code != http.StatusOK || body != string(want) {
		t.Fatalf("GET /api/v1/audit = %d %q, want %q", code, body, want)
	}

	// Filter by resource and action.
	code, _, body = bearerGet(t, ts.URL, "/api/v1/audit?resource=source&action=create", ro)
	if code != http.StatusOK {
		t.Fatalf("filtered status = %d (%s)", code, body)
	}
	var got []wire.AuditEntryView
	decodeData(t, body, &got)
	if len(got) != 1 || got[0].ResourceName != "infra" {
		t.Fatalf("filtered = %+v, want source/infra", got)
	}

	// Duration since filter.
	code, _, body = bearerGet(t, ts.URL, "/api/v1/audit?since=45m", ro)
	if code != http.StatusOK {
		t.Fatalf("since duration status = %d (%s)", code, body)
	}
	decodeData(t, body, &got)
	if len(got) != 2 {
		t.Fatalf("since=45m count = %d, want 2 (%+v)", len(got), got)
	}

	// RFC3339 until + limit.
	until := now.Add(-20 * time.Minute).Format(time.RFC3339)
	code, _, body = bearerGet(t, ts.URL, "/api/v1/audit?until="+until+"&limit=1", ro)
	if code != http.StatusOK {
		t.Fatalf("until+limit status = %d (%s)", code, body)
	}
	decodeData(t, body, &got)
	if len(got) != 1 || got[0].ResourceName != "infra" {
		t.Fatalf("until+limit = %+v, want infra", got)
	}

	// Malformed parameters -> 400 invalid_argument.
	for _, bad := range []string{
		"/api/v1/audit?since=nope",
		"/api/v1/audit?until=nope",
		"/api/v1/audit?since=-5m",
		"/api/v1/audit?limit=-1",
		"/api/v1/audit?limit=abc",
	} {
		code, _, body = bearerGet(t, ts.URL, bad, ro)
		if code != http.StatusBadRequest {
			t.Errorf("%s status = %d, want 400 (%s)", bad, code, body)
		}
		if kind, ecode, _ := decodeEnvelope(t, body); kind != wire.KindError || ecode != codeInvalidArgument {
			t.Errorf("%s envelope = %s", bad, body)
		}
	}
}

func TestAPIAuditRecordsAdminMutationsValuesFree(t *testing.T) {
	h := newHarness(t)
	ts := httptest.NewServer(h.server.Handler())
	defer ts.Close()
	op := h.mint(t, "op", "operator")
	ro := h.mint(t, "ro", "readonly")
	root := t.TempDir()

	runAPICalls(t, ts.URL, op, []apiCall{
		{"source add path", http.MethodPost, "/api/v1/sources", `{"name":"infra","path":"` + root + `"}`, http.StatusOK, `"kind":"path"`},
		{"source egress", http.MethodPut, "/api/v1/sources/infra/egress", `{"ports":[443]}`, http.StatusOK, `"extra_egress_ports":[443]`},
		{"source add git", http.MethodPost, "/api/v1/sources", `{"name":"fleet","url":"git@forge.invalid:me/fleet.git"}`, http.StatusOK, `"public_key":"ssh-ed25519 `},
		{"secret add", http.MethodPost, "/api/v1/secrets", `{"name":"team/api","value":"cGw0MW50M3h0LXNlY3JldC12YWx1ZQ=="}`, http.StatusOK, `"bytes":22`},
		{"secret replace", http.MethodPut, "/api/v1/secrets/team%2Fapi", `{"value":"b3RoZXItc2VjcmV0"}`, http.StatusOK, `"bytes":12`},
		{"run-secret bind", http.MethodPost, "/api/v1/run-secrets/app", `{"env_name":"API_TOKEN","secret":"team/api"}`, http.StatusOK, `"env_name":"API_TOKEN"`},
		{"source run-secrets", http.MethodPut, "/api/v1/sources/infra/run-secrets", `{"binding":"app"}`, http.StatusOK, `"default_run_secrets":"app"`},
		{"source clear run-secrets", http.MethodPut, "/api/v1/sources/infra/run-secrets", `{"binding":""}`, http.StatusOK, `"name":"infra"`},
		{"run-secret rm", http.MethodDelete, "/api/v1/run-secrets/app", "", http.StatusOK, `"binding":"app"`},
		{"secret rm", http.MethodDelete, "/api/v1/secrets/team%2Fapi", "", http.StatusOK, `"name":"team/api"`},
		{"source rm", http.MethodDelete, "/api/v1/sources/infra", "", http.StatusOK, `"name":"infra"`},
	})

	code, _, body := bearerGet(t, ts.URL, "/api/v1/audit?limit=0", ro)
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/audit = %d (%s)", code, body)
	}
	var entries []wire.AuditEntryView
	decodeData(t, body, &entries)
	if len(entries) != 11 {
		t.Fatalf("audit count = %d, want 11: %s", len(entries), body)
	}
	for _, e := range entries {
		if e.ActorKind != "token" || e.ActorName != "op" || e.Face != "api" {
			t.Errorf("entry %+v missing token op via api", e)
		}
	}
	for _, banned := range []string{
		op, ro,
		"pl41nt3xt-secret-value", "cGw0MW50M3h0LXNlY3JldC12YWx1ZQ==",
		"other-secret", "b3RoZXItc2VjcmV0",
		"ssh-ed25519", "-----BEGIN",
	} {
		if strings.Contains(body, banned) {
			t.Fatalf("audit log leaked sensitive material %q: %s", banned, body)
		}
	}
}

func TestAPIAuditRecordsAutomationAndConfigMutations(t *testing.T) {
	h := newHarness(t)
	ts := httptest.NewServer(h.server.Handler())
	defer ts.Close()
	op := h.mint(t, "op", "operator")
	ro := h.mint(t, "ro", "readonly")

	runAPICalls(t, ts.URL, op, []apiCall{
		{"schedule add", http.MethodPost, "/api/v1/schedules", `{"name":"tick","cron":"@every 1h","kind":"shell","argv":["echo","secret-arg"]}`, http.StatusOK, `"name":"tick"`},
		{"schedule disable", http.MethodPost, "/api/v1/schedules/tick/disable", "", http.StatusOK, `"enabled":false`},
		{"schedule enable", http.MethodPost, "/api/v1/schedules/tick/enable", "", http.StatusOK, `"enabled":true`},
		{"schedule rm", http.MethodDelete, "/api/v1/schedules/tick", "", http.StatusOK, `"name":"tick"`},
		{"rule add", http.MethodPost, "/api/v1/rules", `{"name":"r","expr":"true","action":"shell","argv":["notify","--token=hunter2"]}`, http.StatusOK, `"name":"r"`},
		{"rule disable", http.MethodPost, "/api/v1/rules/r/disable", "", http.StatusOK, `"enabled":false`},
		{"rule enable", http.MethodPost, "/api/v1/rules/r/enable", "", http.StatusOK, `"enabled":true`},
		{"rule rm", http.MethodDelete, "/api/v1/rules/r", "", http.StatusOK, `"name":"r"`},
		{"check add", http.MethodPost, "/api/v1/checks", `{"name":"gw","kind":"tcp","interval":"5m","targets":["gw=192.168.1.1:22"]}`, http.StatusOK, `"name":"gw"`},
		{"check update", http.MethodPut, "/api/v1/checks/gw", `{"interval":"10m","targets":["gw=192.168.1.2:22"]}`, http.StatusOK, `"interval_s":600`},
		{"check disable", http.MethodPost, "/api/v1/checks/gw/disable", "", http.StatusOK, `"enabled":false`},
		{"check enable", http.MethodPost, "/api/v1/checks/gw/enable", "", http.StatusOK, `"enabled":true`},
		{"netgroup add", http.MethodPost, "/api/v1/netgroups", `{"name":"home","prefixes":"192.168.0.0/16"}`, http.StatusOK, `"name":"home"`},
		{"netgroup update", http.MethodPut, "/api/v1/netgroups/home", `{"prefixes":"10.0.0.0/8"}`, http.StatusOK, `"name":"home"`},
	})

	// Silences, mutes, and deletes returning 204.
	code, _, body := bearerPost(t, ts.URL, "/api/v1/silences", op, `{"scope_kind":"host","scope_value":"node-a","for":"1h"}`, nil)
	if code != http.StatusOK {
		t.Fatalf("silence create = %d (%s)", code, body)
	}
	var sil wire.SilenceView
	decodeData(t, body, &sil)
	if code, rb := bearerDelete(t, ts.URL, "/api/v1/silences/"+itoa64(sil.ID), op); code != http.StatusNoContent {
		t.Fatalf("silence delete = %d (%s)", code, rb)
	}

	code, _, body = bearerPost(t, ts.URL, "/api/v1/mutes", op, `{"scope_kind":"global","for":"1h"}`, nil)
	if code != http.StatusOK {
		t.Fatalf("mute create = %d (%s)", code, body)
	}
	var mute wire.MuteView
	decodeData(t, body, &mute)
	if code, rb := bearerDelete(t, ts.URL, "/api/v1/mutes/"+itoa64(mute.ID), op); code != http.StatusNoContent {
		t.Fatalf("mute delete = %d (%s)", code, rb)
	}
	if code, rb := bearerDelete(t, ts.URL, "/api/v1/checks/gw", op); code != http.StatusNoContent {
		t.Fatalf("check delete = %d (%s)", code, rb)
	}
	if code, rb := bearerDelete(t, ts.URL, "/api/v1/netgroups/home", op); code != http.StatusNoContent {
		t.Fatalf("netgroup delete = %d (%s)", code, rb)
	}

	code, _, body = bearerGet(t, ts.URL, "/api/v1/audit?limit=0", ro)
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/audit = %d (%s)", code, body)
	}
	var entries []wire.AuditEntryView
	decodeData(t, body, &entries)
	if len(entries) != 20 {
		t.Fatalf("audit count = %d, want 20: %s", len(entries), body)
	}
	for _, banned := range []string{op, ro, "hunter2", "secret-arg"} {
		if strings.Contains(body, banned) {
			t.Fatalf("audit log leaked %q: %s", banned, body)
		}
	}

	// Verify resource breakdown counts.
	counts := map[string]int{}
	for _, e := range entries {
		counts[e.ResourceKind]++
		if e.ActorName != "op" || e.Face != "api" {
			t.Errorf("unexpected actor on %+v", e)
		}
	}
	want := map[string]int{
		"schedule": 4,
		"rule":     4,
		"check":    5,
		"netgroup": 3,
		"silence":  2,
		"mute":     2,
	}
	for k, n := range want {
		if counts[k] != n {
			b, _ := json.Marshal(counts)
			t.Errorf("resource %q count = %d, want %d (all=%s)", k, counts[k], n, b)
		}
	}
}

func TestAPIAuditRecordsSourceSync(t *testing.T) {
	h := newHarness(t)
	ts := httptest.NewServer(h.server.Handler())
	defer ts.Close()
	op := h.mint(t, "op", "operator")
	ro := h.mint(t, "ro", "readonly")
	ctx := context.Background()

	repoPath, wantSHA := testGitRepo(t)
	if _, err := h.store.CreateSource(ctx, store.Source{
		Name: "git-infra", Kind: store.SourceGit, URI: repoPath, Ref: "refs/heads/main", Enabled: true,
	}); err != nil {
		t.Fatalf("CreateSource: %v", err)
	}

	code, _, body := bearerPost(t, ts.URL, "/api/v1/sources/git-infra/sync", op, "", nil)
	if code != http.StatusOK || !strings.Contains(body, wantSHA) {
		t.Fatalf("POST /api/v1/sources/git-infra/sync = %d (%s)", code, body)
	}

	code, _, body = bearerGet(t, ts.URL, "/api/v1/audit?resource=source&action=sync", ro)
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/audit = %d (%s)", code, body)
	}
	var entries []wire.AuditEntryView
	decodeData(t, body, &entries)
	if len(entries) != 1 || entries[0].ResourceName != "git-infra" || !strings.Contains(string(entries[0].Summary), wantSHA) {
		t.Fatalf("sync audit entries = %+v, want git-infra with sha %s", entries, wantSHA)
	}
}

func TestAPIAuditCursorPagination(t *testing.T) {
	h := newHarness(t)
	ts := httptest.NewServer(h.server.Handler())
	defer ts.Close()
	ro := h.mint(t, "ro", "readonly")
	ctx := context.Background()

	t0 := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	for i, name := range []string{"a1", "a2", "a3"} {
		if _, err := h.store.AppendAudit(ctx, store.AuditEntry{
			Ts: t0.Add(time.Duration(i+1) * 200 * time.Millisecond), ActorKind: "local", Face: "cli", Action: "create", ResourceKind: "secret", ResourceName: name,
		}); err != nil {
			t.Fatalf("AppendAudit: %v", err)
		}
	}

	code, _, body := bearerGet(t, ts.URL, "/api/v1/audit?limit=2", ro)
	if code != http.StatusOK {
		t.Fatalf("page 1 = %d (%s)", code, body)
	}
	var page1 []wire.AuditEntryView
	decodeData(t, body, &page1)
	if len(page1) != 2 || page1[0].ResourceName != "a3" || page1[1].ResourceName != "a2" {
		t.Fatalf("page 1 = %+v, want [a3, a2]", page1)
	}

	parsedTs, err := time.Parse(time.RFC3339Nano, page1[1].Ts)
	if err != nil {
		t.Fatalf("parse page1[1].Ts %q: %v", page1[1].Ts, err)
	}
	cursor := itoa64(parsedTs.UTC().UnixMilli()) + ":" + itoa64(page1[1].ID)
	code, _, body = bearerGet(t, ts.URL, "/api/v1/audit?limit=2&cursor="+cursor, ro)
	if code != http.StatusOK {
		t.Fatalf("page 2 = %d (%s)", code, body)
	}
	var page2 []wire.AuditEntryView
	decodeData(t, body, &page2)
	if len(page2) != 1 || page2[0].ResourceName != "a1" {
		t.Fatalf("page 2 = %+v, want [a1]", page2)
	}

	for _, bad := range []string{
		"/api/v1/audit?cursor=bad",
		"/api/v1/audit?cursor=-1:1",
		"/api/v1/audit?cursor=100:0",
	} {
		code, _, body = bearerGet(t, ts.URL, bad, ro)
		if code != http.StatusBadRequest {
			t.Errorf("%s status = %d, want 400 (%s)", bad, code, body)
		}
	}
}

func TestAPIAuditSilenceAndMuteAcceptTokenShapedScopeValue(t *testing.T) {
	h := newHarness(t)
	ts := httptest.NewServer(h.server.Handler())
	defer ts.Close()
	op := h.mint(t, "op", "operator")
	ro := h.mint(t, "ro", "readonly")

	code, _, body := bearerPost(t, ts.URL, "/api/v1/silences", op, `{"scope_kind":"host","scope_value":"exo_1_abcdefgh","for":"1h"}`, nil)
	if code != http.StatusOK {
		t.Fatalf("silence with token-shaped scope_value = %d (%s)", code, body)
	}
	code, _, body = bearerPost(t, ts.URL, "/api/v1/mutes", op, `{"scope_kind":"alert","scope_value":"exo_1_abcdefgh","for":"1h"}`, nil)
	if code != http.StatusOK {
		t.Fatalf("mute with token-shaped scope_value = %d (%s)", code, body)
	}

	code, _, body = bearerGet(t, ts.URL, "/api/v1/audit?limit=10", ro)
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/audit = %d (%s)", code, body)
	}
	if strings.Contains(body, "exo_1_abcdefgh") {
		t.Fatalf("audit leaked raw scope_value: %s", body)
	}
}

func TestAPISourceDeleteCachePurgeFailureRecordsFalse(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses 0500 directory permission errors")
	}
	h := newHarness(t)
	ts := httptest.NewServer(h.server.Handler())
	defer ts.Close()
	op := h.mint(t, "op", "operator")
	ro := h.mint(t, "ro", "readonly")
	root := t.TempDir()

	code, _, body := bearerPost(t, ts.URL, "/api/v1/sources", op, `{"name":"cached","path":"`+root+`"}`, nil)
	if code != http.StatusOK {
		t.Fatalf("source add = %d (%s)", code, body)
	}
	cacheDir := filepath.Join(h.dir, "cache", "python", deps.SourceKey(root))
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cacheDir, "keep"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(cacheDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(cacheDir, 0o700) })

	code, rb := bearerDelete(t, ts.URL, "/api/v1/sources/cached", op)
	if code != http.StatusOK {
		t.Fatalf("source rm = %d (%s)", code, rb)
	}
	if !strings.Contains(rb, `"caches_removed":false`) {
		t.Fatalf("expected caches_removed:false on purge error, got %s", rb)
	}
	code, _, auditBody := bearerGet(t, ts.URL, "/api/v1/audit?resource=source&action=delete", ro)
	if code != http.StatusOK {
		t.Fatalf("GET audit = %d (%s)", code, auditBody)
	}
	if !strings.Contains(auditBody, `"caches_removed":false`) {
		t.Fatalf("expected caches_removed:false in audit entry, got %s", auditBody)
	}
}
