package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"exocomp.dev/exocomp/internal/client"
	"exocomp.dev/exocomp/internal/policy"
	"exocomp.dev/exocomp/internal/queue"
	"exocomp.dev/exocomp/internal/reactive"
	"exocomp.dev/exocomp/internal/secrets"
	"exocomp.dev/exocomp/internal/store"
	"exocomp.dev/exocomp/internal/web"
	"exocomp.dev/exocomp/internal/wire"
)

// seedPendingApproval routes a require_approval plan through `workspace apply
// --plan`, the same local, no-daemon path TestApplyGatesRequireApprovalPlan
// exercises, and returns the pending approval it created. It is the cheapest
// way to a real approval row: real TokenHash, real gated job, no daemon.
func seedPendingApproval(t *testing.T, ws string) (*store.Store, store.Approval) {
	t.Helper()
	st, artifactID := seedPlan(t, ws)
	ctx := context.Background()

	art, err := st.GetArtifact(ctx, artifactID)
	if err != nil {
		t.Fatalf("get artifact: %v", err)
	}
	if err := recordPlanVerdict(ctx, st, &strings.Builder{}, art.JobID, art.ID,
		policy.Verdict{Policy: "gate-changes", Action: store.PolicyRequireApproval}); err != nil {
		t.Fatalf("recordPlanVerdict: %v", err)
	}

	if out, err := runCobra(t, newWorkspaceCmd, "apply", ws, "--plan", strconv.FormatInt(artifactID, 10)); err != nil {
		t.Fatalf("gated apply: %v (%s)", err, out)
	}

	pending, err := st.ListApprovals(ctx, true)
	if err != nil {
		t.Fatalf("list approvals: %v", err)
	}
	if len(pending) != 1 {
		t.Fatalf("gated apply created %d pending approvals, want 1", len(pending))
	}
	return st, pending[0]
}

// TestApprovalDecideApprove proves --approve routes through the real
// fail-closed seam: it releases the gated job to queued and reports the
// outcome.
func TestApprovalDecideApprove(t *testing.T) {
	initForKit(t)
	st, approval := seedPendingApproval(t, "homelab")
	ctx := context.Background()

	out, err := runCobra(t, newApprovalCmd, "decide", strconv.FormatInt(approval.ID, 10), "--approve")
	if err != nil {
		t.Fatalf("approval decide --approve: %v (%s)", err, out)
	}
	if !strings.Contains(out, "approved") {
		t.Fatalf("decide output = %q, want it to say approved", out)
	}

	decided, err := st.GetApproval(ctx, approval.ID)
	if err != nil {
		t.Fatalf("get approval: %v", err)
	}
	if decided.State != store.ApprovalApproved {
		t.Fatalf("approval state = %s, want approved", decided.State)
	}
	job, err := st.GetJob(ctx, approval.JobID)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if job.State != store.StateQueued {
		t.Fatalf("released job state = %s, want queued", job.State)
	}
}

// TestApprovalDecideReject proves --reject cancels the gated job rather than
// releasing it.
func TestApprovalDecideReject(t *testing.T) {
	initForKit(t)
	st, approval := seedPendingApproval(t, "homelab")
	ctx := context.Background()

	out, err := runCobra(t, newApprovalCmd, "decide", strconv.FormatInt(approval.ID, 10), "--reject")
	if err != nil {
		t.Fatalf("approval decide --reject: %v (%s)", err, out)
	}
	if !strings.Contains(out, "rejected") {
		t.Fatalf("decide output = %q, want it to say rejected", out)
	}

	decided, err := st.GetApproval(ctx, approval.ID)
	if err != nil {
		t.Fatalf("get approval: %v", err)
	}
	if decided.State != store.ApprovalRejected {
		t.Fatalf("approval state = %s, want rejected", decided.State)
	}
	job, err := st.GetJob(ctx, approval.JobID)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if job.State != store.StateCancelled {
		t.Fatalf("rejected job state = %s, want cancelled", job.State)
	}
}

// TestApprovalDecideAlreadyDecidedFailsClosed proves a second decision on the
// same id changes nothing further and fails closed (nonzero exit), matching
// the invariant a used decision link already honors.
func TestApprovalDecideAlreadyDecidedFailsClosed(t *testing.T) {
	initForKit(t)
	st, approval := seedPendingApproval(t, "homelab")
	ctx := context.Background()

	if out, err := runCobra(t, newApprovalCmd, "decide", strconv.FormatInt(approval.ID, 10), "--approve"); err != nil {
		t.Fatalf("first decide: %v (%s)", err, out)
	}
	beforeJob, err := st.GetJob(ctx, approval.JobID)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}

	out, err := runCobra(t, newApprovalCmd, "decide", strconv.FormatInt(approval.ID, 10), "--reject")
	if err == nil {
		t.Fatalf("a second decision on an already-decided approval succeeded: %s", out)
	}
	if !strings.Contains(err.Error(), "already been used") {
		t.Fatalf("second-decide error = %v, want it to name the used link", err)
	}

	// Idempotent: the settled job did not move again (a reject after an
	// approve must not cancel the already-released job).
	afterJob, err := st.GetJob(ctx, approval.JobID)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if afterJob.State != beforeJob.State {
		t.Fatalf("job moved from %s to %s on the losing decide", beforeJob.State, afterJob.State)
	}
}

// TestApprovalDecideUnknownIDFailsClosed proves an id naming no approval fails
// closed with a clear error rather than a panic or a silent no-op.
func TestApprovalDecideUnknownIDFailsClosed(t *testing.T) {
	initForKit(t)

	out, err := runCobra(t, newApprovalCmd, "decide", "999999", "--approve")
	if err == nil {
		t.Fatalf("decide on an unknown id succeeded: %s", out)
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Fatalf("unknown-id error = %v, want it to say not found", err)
	}
}

// TestApprovalDecideRequiresExactlyOneFlag proves neither flag and both flags
// are both refused, so the CLI never guesses a decision.
func TestApprovalDecideRequiresExactlyOneFlag(t *testing.T) {
	initForKit(t)
	_, approval := seedPendingApproval(t, "homelab")
	id := strconv.FormatInt(approval.ID, 10)

	if out, err := runCobra(t, newApprovalCmd, "decide", id); err == nil {
		t.Fatalf("decide with neither flag succeeded: %s", out)
	}
	if out, err := runCobra(t, newApprovalCmd, "decide", id, "--approve", "--reject"); err == nil {
		t.Fatalf("decide with both flags succeeded: %s", out)
	}
}

// TestApprovalDecideJSON proves --output json emits the decision through the
// wire success envelope on a real decision, and the wire error envelope on a
// fail-closed one.
func TestApprovalDecideJSON(t *testing.T) {
	initForKit(t)
	_, approval := seedPendingApproval(t, "homelab")
	id := strconv.FormatInt(approval.ID, 10)

	out, err := run(t, "approval", "decide", id, "--approve", "--output", "json")
	if err != nil {
		t.Fatalf("json decide: %v (%s)", err, out)
	}
	var success struct {
		SchemaVersion int    `json:"schema_version"`
		Kind          string `json:"kind"`
		Data          struct {
			ApprovalID int64  `json:"approval_id"`
			Outcome    string `json:"outcome"`
			Message    string `json:"message"`
		} `json:"data"`
	}
	if jerr := json.Unmarshal([]byte(out), &success); jerr != nil {
		t.Fatalf("decode success envelope: %v (%s)", jerr, out)
	}
	if success.Kind != "approval.decision" {
		t.Fatalf("kind = %q, want approval.decision", success.Kind)
	}
	if success.Data.ApprovalID != approval.ID || success.Data.Outcome != "approved" {
		t.Fatalf("data = %+v, want approval %d approved", success.Data, approval.ID)
	}

	out, err = run(t, "approval", "decide", id, "--reject", "--output", "json")
	if err == nil {
		t.Fatalf("re-deciding a settled approval succeeded: %s", out)
	}
	var failure struct {
		Kind  string `json:"kind"`
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if jerr := json.Unmarshal([]byte(out), &failure); jerr != nil {
		t.Fatalf("decode error envelope: %v (%s)", jerr, out)
	}
	if failure.Kind != "error" || failure.Error.Code != "conflict" {
		t.Fatalf("failure envelope = %+v, want kind error / code conflict", failure)
	}
}

func TestApprovalDecideRemoteTokenPrecedence(t *testing.T) {
	withConfigHome(t)
	var mu sync.Mutex
	var gotDecideAuth, gotListAuth string
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/approvals/{id}/decision", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotDecideAuth = r.Header.Get("Authorization")
		mu.Unlock()
		_ = wire.WriteSuccess(w, client.KindDecision,
			client.Decision{ApprovalID: 4, Outcome: "approved", Message: "approval 4 approved"})
	})
	mux.HandleFunc("GET /api/v1/approvals", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotListAuth = r.Header.Get("Authorization")
		mu.Unlock()
		_ = wire.WriteSuccess(w, wire.KindApprovalList, []wire.ApprovalView{})
	})
	srv := httptest.NewTLSServer(mux)
	defer srv.Close()
	fp := client.Fingerprint(srv.Certificate().Raw)

	save := func(entry hostEntry) {
		if err := saveHostsConfig(hostsConfig{Default: "box", Hosts: map[string]hostEntry{"box": entry}}); err != nil {
			t.Fatal(err)
		}
	}
	readDecideAuth := func() string {
		mu.Lock()
		defer mu.Unlock()
		return gotDecideAuth
	}
	readListAuth := func() string {
		mu.Lock()
		defer mu.Unlock()
		return gotListAuth
	}

	// 1. entry.Token fallback when neither approve token nor env is set.
	t.Setenv(tokenEnv, "")
	t.Setenv("EXOCOMP_APPROVE_TOKEN", "")
	save(hostEntry{Endpoint: srv.URL, Fingerprint: fp, Token: "entry-op"})
	if _, _, err := runRoot(t, []string{"--remote", "box", "approval", "decide", "4", "--approve"}); err != nil {
		t.Fatalf("decide (entry.Token): %v", err)
	}
	if got := readDecideAuth(); got != "Bearer entry-op" {
		t.Fatalf("entry.Token fallback auth = %q, want Bearer entry-op", got)
	}

	// 2. EXOCOMP_TOKEN beats entry.Token when no approve token is set.
	t.Setenv(tokenEnv, "env-op")
	if _, _, err := runRoot(t, []string{"--remote", "box", "approval", "decide", "4", "--approve"}); err != nil {
		t.Fatalf("decide (EXOCOMP_TOKEN): %v", err)
	}
	if got := readDecideAuth(); got != "Bearer env-op" {
		t.Fatalf("EXOCOMP_TOKEN auth = %q, want Bearer env-op", got)
	}

	// 3. entry.ApproveToken beats EXOCOMP_TOKEN and entry.Token.
	save(hostEntry{Endpoint: srv.URL, Fingerprint: fp, Token: "entry-op", ApproveToken: "entry-ap"})
	if _, _, err := runRoot(t, []string{"--remote", "box", "approval", "decide", "4", "--approve"}); err != nil {
		t.Fatalf("decide (entry.ApproveToken): %v", err)
	}
	if got := readDecideAuth(); got != "Bearer entry-ap" {
		t.Fatalf("entry.ApproveToken auth = %q, want Bearer entry-ap", got)
	}

	// Non-decide reads still use remoteClient (EXOCOMP_TOKEN / entry.Token), not ApproveToken.
	if _, _, err := runRoot(t, []string{"--remote", "box", "approval", "list"}); err != nil {
		t.Fatalf("approval list: %v", err)
	}
	if got := readListAuth(); got != "Bearer env-op" {
		t.Fatalf("approval list auth = %q, want Bearer env-op (remoteClient must not use approve token)", got)
	}

	// 4. EXOCOMP_APPROVE_TOKEN beats entry.ApproveToken.
	t.Setenv("EXOCOMP_APPROVE_TOKEN", "env-ap")
	if _, _, err := runRoot(t, []string{"--remote", "box", "approval", "decide", "4", "--approve"}); err != nil {
		t.Fatalf("decide (EXOCOMP_APPROVE_TOKEN): %v", err)
	}
	if got := readDecideAuth(); got != "Bearer env-ap" {
		t.Fatalf("EXOCOMP_APPROVE_TOKEN auth = %q, want Bearer env-ap", got)
	}

	// 5. Explicit --token beats EXOCOMP_APPROVE_TOKEN and entry.ApproveToken.
	if _, _, err := runRoot(t, []string{"--remote", "box", "--token", "flag-ap", "approval", "decide", "4", "--approve"}); err != nil {
		t.Fatalf("decide (--token): %v", err)
	}
	if got := readDecideAuth(); got != "Bearer flag-ap" {
		t.Fatalf("--token override auth = %q, want Bearer flag-ap", got)
	}
}

func TestApprovalDecideRemoteForbiddenHintWithoutApproveToken(t *testing.T) {
	withConfigHome(t)
	t.Setenv(tokenEnv, "")
	t.Setenv("EXOCOMP_APPROVE_TOKEN", "")
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_ = wire.WriteErrorValue(w, wire.NewError(wire.CodeForbidden, "this token's scope may not decide approvals"))
	}))
	defer srv.Close()
	if err := saveHostsConfig(hostsConfig{Default: "box", Hosts: map[string]hostEntry{
		"box": {Endpoint: srv.URL, Fingerprint: client.Fingerprint(srv.Certificate().Raw), Token: "op-only"},
	}}); err != nil {
		t.Fatal(err)
	}

	// Text mode includes actionable hint naming `exocomp login --approve-token` and keeps exit code 4.
	_, _, err := runRoot(t, []string{"--remote", "box", "approval", "decide", "4", "--approve"})
	if err == nil {
		t.Fatal("expected forbidden error")
	}
	if code := exitCodeFor(err); code != 4 {
		t.Fatalf("exitCodeFor = %d, want 4", code)
	}
	if !strings.Contains(err.Error(), "exocomp login --approve-token") {
		t.Fatalf("text error = %q, want hint naming `exocomp login --approve-token`", err.Error())
	}

	// JSON mode preserves taxonomy code "forbidden", non-zero exit 4, and hint field.
	out, _, err := runRoot(t, []string{"--remote", "box", "--output", "json", "approval", "decide", "4", "--approve"})
	if err == nil {
		t.Fatal("expected forbidden error in json mode")
	}
	if code := exitCodeFor(err); code != 4 {
		t.Fatalf("json exitCodeFor = %d, want 4", code)
	}
	var env struct {
		Kind  string `json:"kind"`
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Hint    string `json:"hint"`
		} `json:"error"`
	}
	if jerr := json.Unmarshal([]byte(out), &env); jerr != nil {
		t.Fatalf("decode error envelope: %v (%s)", jerr, out)
	}
	if env.Kind != "error" || env.Error.Code != wire.CodeForbidden {
		t.Fatalf("json envelope = %+v, want error/forbidden", env)
	}
	if !strings.Contains(env.Error.Hint, "exocomp login --approve-token") {
		t.Fatalf("json error.hint = %q, want hint naming `exocomp login --approve-token`", env.Error.Hint)
	}
}

func TestApprovalDecideRemoteForbiddenWithApproveTokenPreservesReason(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_ = wire.WriteErrorValue(w, wire.NewError(wire.CodeForbidden,
			"this token asked for the gated job; it may not decide its own approval"))
	}))
	defer srv.Close()
	fp := client.Fingerprint(srv.Certificate().Raw)

	cases := []struct {
		name  string
		entry hostEntry
		envAp string
		args  []string
	}{
		{
			name:  "stored approve_token",
			entry: hostEntry{Endpoint: srv.URL, Fingerprint: fp, Token: "op", ApproveToken: "ap"},
			args:  []string{"--remote", "box", "approval", "decide", "4", "--approve"},
		},
		{
			name:  "EXOCOMP_APPROVE_TOKEN",
			entry: hostEntry{Endpoint: srv.URL, Fingerprint: fp, Token: "op"},
			envAp: "ap-env",
			args:  []string{"--remote", "box", "approval", "decide", "4", "--approve"},
		},
		{
			name:  "explicit --token",
			entry: hostEntry{Endpoint: srv.URL, Fingerprint: fp, Token: "op"},
			args:  []string{"--remote", "box", "--token", "explicit-tok", "approval", "decide", "4", "--approve"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withConfigHome(t)
			t.Setenv(tokenEnv, "")
			t.Setenv("EXOCOMP_APPROVE_TOKEN", tc.envAp)
			if err := saveHostsConfig(hostsConfig{Default: "box", Hosts: map[string]hostEntry{"box": tc.entry}}); err != nil {
				t.Fatal(err)
			}

			_, _, err := runRoot(t, tc.args)
			if err == nil {
				t.Fatal("expected forbidden error")
			}
			if strings.Contains(err.Error(), "exocomp login --approve-token") {
				t.Fatalf("text error unexpectedly added approve-token hint: %v", err)
			}
			if !strings.Contains(err.Error(), "may not decide its own approval") {
				t.Fatalf("text error lost server message: %v", err)
			}

			jsonArgs := append([]string{"--output", "json"}, tc.args...)
			out, _, err := runRoot(t, jsonArgs)
			if err == nil {
				t.Fatal("expected forbidden error in json mode")
			}
			if strings.Contains(out, "exocomp login --approve-token") {
				t.Fatalf("json output unexpectedly added approve-token hint: %s", out)
			}
			if !strings.Contains(out, `"code":"forbidden"`) {
				t.Fatalf("json output missing forbidden code: %s", out)
			}
		})
	}
}

func TestApprovalDecideRemoteEndToEndWithDualTokens(t *testing.T) {
	if testing.Short() {
		t.Skip("integration")
	}
	withConfigHome(t)
	t.Setenv(tokenEnv, "")
	t.Setenv("EXOCOMP_APPROVE_TOKEN", "")
	dir := t.TempDir()
	ctx := context.Background()

	env, _, err := secrets.Init(dir, nil)
	if err != nil {
		t.Fatalf("secrets.Init: %v", err)
	}
	defer func() { _ = env.Close() }()
	st, err := store.Open(filepath.Join(dir, "exocomp.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	q := queue.New(st, enqueueOnly{}, queue.Options{Workers: 1})
	eng, err := reactive.New(reactive.Options{Store: st, Queue: q, Deriver: env})
	if err != nil {
		t.Fatalf("reactive.New: %v", err)
	}
	srv, err := web.New(web.Options{Store: st, Deriver: env, Decider: eng, Engine: eng, DataDir: dir})
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}
	ts := httptest.NewTLSServer(srv.Handler())
	defer ts.Close()

	opTok, _, err := web.MintToken(ctx, st, "alice-op", store.ScopeOperator, "", 0)
	if err != nil {
		t.Fatalf("MintToken op: %v", err)
	}
	apTok, _, err := web.MintToken(ctx, st, "alice-ap", store.ScopeApprove, "", 0)
	if err != nil {
		t.Fatalf("MintToken ap: %v", err)
	}

	job, err := q.EnqueueGated(ctx, queue.Spec{Runbook: "deploy", Kind: "shell", Trigger: "manual", Argv: []string{"/bin/true"}})
	if err != nil {
		t.Fatalf("EnqueueGated: %v", err)
	}
	_, tokHash, err := reactive.ApprovalToken(env, job.ID)
	if err != nil {
		t.Fatalf("ApprovalToken: %v", err)
	}
	now := time.Now().UTC()
	approval, err := st.CreateApproval(ctx, store.Approval{
		JobID: job.ID, TokenHash: tokHash, RequestedAt: now, ExpiresAt: now.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("CreateApproval: %v", err)
	}

	if _, _, err := runRoot(t, []string{
		"login", ts.URL, "--name", "box", "--token", opTok, "--assume-yes",
	}); err != nil {
		t.Fatalf("login op: %v", err)
	}

	// Operator token alone hits real canApprove 403 and gives actionable hint.
	_, _, err = runRoot(t, []string{
		"--remote", "box", "approval", "decide", strconv.FormatInt(approval.ID, 10), "--approve",
	})
	if err == nil || exitCodeFor(err) != 4 || !strings.Contains(err.Error(), "exocomp login --approve-token") {
		t.Fatalf("operator decide = %v, want forbidden (exit 4) with approve-token hint", err)
	}

	// Update existing alias with --approve-token alone (preserving opTok).
	if _, _, err := runRoot(t, []string{
		"login", ts.URL, "--name", "box", "--approve-token", apTok, "--assume-yes",
	}); err != nil {
		t.Fatalf("login --approve-token: %v", err)
	}
	cfg, _ := loadHostsConfig()
	if cfg.Hosts["box"].Token != opTok || cfg.Hosts["box"].ApproveToken != apTok {
		t.Fatalf("hosts entry after dual-slot login = %+v", cfg.Hosts["box"])
	}

	// Remote approval list works with operator token, and approval decide succeeds with approve_token.
	if _, _, err := runRoot(t, []string{"--remote", "box", "approval", "list"}); err != nil {
		t.Fatalf("remote approval list: %v", err)
	}
	out, _, err := runRoot(t, []string{
		"--remote", "box", "approval", "decide", strconv.FormatInt(approval.ID, 10), "--approve",
	})
	if err != nil {
		t.Fatalf("remote approval decide with dual slot: %v (%s)", err, out)
	}
	if !strings.Contains(out, "approved") {
		t.Fatalf("decide output = %q, want approved", out)
	}
}
