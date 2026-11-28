package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"exocomp.dev/exocomp/internal/executor"
	"exocomp.dev/exocomp/internal/secrets"
	"exocomp.dev/exocomp/internal/store"
	"exocomp.dev/exocomp/internal/web"
)

func TestServeStreamCapsFlagDefaults(t *testing.T) {
	cmd := newServeCmd()
	want := map[string]string{
		"max-job-streams":                "8",
		"max-job-streams-per-token":      "4",
		"max-approval-streams":           "8",
		"max-approval-streams-per-token": "4",
	}
	for name, def := range want {
		f := cmd.Flags().Lookup(name)
		if f == nil {
			t.Fatalf("serve missing flag --%s", name)
		}
		if f.DefValue != def {
			t.Errorf("--%s default = %q, want %q", name, f.DefValue, def)
		}
	}
}

func TestServeStreamCapsRejectsInvalidBeforeBinding(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{
			name: "job total zero",
			args: []string{"serve", "--max-job-streams", "0", "--max-job-streams-per-token", "1"},
			want: "max-job-streams",
		},
		{
			name: "job total negative",
			args: []string{"serve", "--max-job-streams", "-1"},
			want: "max-job-streams",
		},
		{
			name: "job total over 1024",
			args: []string{"serve", "--max-job-streams", "1025"},
			want: "max-job-streams",
		},
		{
			name: "job per-token zero",
			args: []string{"serve", "--max-job-streams-per-token", "0"},
			want: "max-job-streams-per-token",
		},
		{
			name: "job per-token over 1024",
			args: []string{"serve", "--max-job-streams-per-token", "1025"},
			want: "max-job-streams-per-token",
		},
		{
			name: "job per-token exceeds lowered total",
			args: []string{"serve", "--max-job-streams", "2"},
			want: "max-job-streams-per-token",
		},
		{
			name: "job per-token exceeds explicit total",
			args: []string{"serve", "--max-job-streams", "4", "--max-job-streams-per-token", "5"},
			want: "max-job-streams-per-token",
		},
		{
			name: "approval total zero",
			args: []string{"serve", "--max-approval-streams", "0", "--max-approval-streams-per-token", "1"},
			want: "max-approval-streams",
		},
		{
			name: "approval total over 1024",
			args: []string{"serve", "--max-approval-streams", "1025"},
			want: "max-approval-streams",
		},
		{
			name: "approval per-token zero",
			args: []string{"serve", "--max-approval-streams-per-token", "0"},
			want: "max-approval-streams-per-token",
		},
		{
			name: "approval per-token over 1024",
			args: []string{"serve", "--max-approval-streams-per-token", "1025"},
			want: "max-approval-streams-per-token",
		},
		{
			name: "approval per-token exceeds explicit total",
			args: []string{"serve", "--max-approval-streams", "4", "--max-approval-streams-per-token", "5"},
			want: "max-approval-streams-per-token",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dataHome := t.TempDir()
			t.Setenv("XDG_DATA_HOME", dataHome)
			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			root := newRootCmd()
			root.SetOut(io.Discard)
			root.SetErr(io.Discard)
			root.SetArgs(tc.args)
			err := root.ExecuteContext(ctx)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("args %v err = %v, want error naming %q", tc.args, err, tc.want)
			}

			// Validation happens before opening the store, acquiring flock, or binding sockets.
			entries, readErr := os.ReadDir(dataHome)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if len(entries) != 0 {
				t.Fatalf("invalid caps touched dataHome (%v) before failing", entries)
			}
		})
	}
}

func TestServeStreamCapsBoundaryValues(t *testing.T) {
	valid := []serveOptions{
		defaultServeOptions(),
		{maxJobStreams: 1, maxJobStreamsPerToken: 1, maxApprovalStreams: 1, maxApprovalStreamsPerToken: 1},
		{maxJobStreams: 1024, maxJobStreamsPerToken: 1024, maxApprovalStreams: 1024, maxApprovalStreamsPerToken: 1024},
		{maxJobStreams: 32, maxJobStreamsPerToken: 8, maxApprovalStreams: 16, maxApprovalStreamsPerToken: 4},
	}
	for _, opts := range valid {
		if err := validateStreamCaps(opts); err != nil {
			t.Errorf("validateStreamCaps(%+v) = %v, want nil", opts, err)
		}
	}
}

func TestServeStreamCapsWiredToWebSurface(t *testing.T) {
	if testing.Short() {
		t.Skip("integration")
	}
	dir := initForSource(t)
	ctx := context.Background()

	st, err := store.Open(filepath.Join(dir, "exocomp.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()
	env, err := secrets.Open(dir)
	if err != nil {
		t.Fatalf("open envelope: %v", err)
	}
	defer func() { _ = env.Close() }()
	engine, err := webEngine(st, env)
	if err != nil {
		t.Fatalf("web engine: %v", err)
	}

	token, _, err := web.MintToken(ctx, st, "laptop", store.ScopeOperator, "", 0)
	if err != nil {
		t.Fatalf("mint token: %v", err)
	}
	job, err := st.CreateJob(ctx, store.NewJob{
		Runbook: "site.yml", Kind: executor.KindAnsible, Trigger: "manual",
	})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}

	caps := streamCaps{
		maxJobStreams:              2,
		maxJobStreamsPerToken:      1,
		maxApprovalStreams:         2,
		maxApprovalStreamsPerToken: 1,
	}
	surface, err := startWebSurfaceWithCaps(ctx, st, env, dir, engine, nil, nil,
		"", "127.0.0.1:0", true, nil, caps, io.Discard)
	if err != nil {
		t.Fatalf("startWebSurfaceWithCaps: %v", err)
	}
	defer func() {
		shCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		_ = surface.Shutdown(shCtx)
	}()

	_, port, err := net.SplitHostPort(surface.addr)
	if err != nil {
		t.Fatalf("split addr %q: %v", surface.addr, err)
	}
	baseURL := "http://127.0.0.1:" + port
	hc := &http.Client{Timeout: 3 * time.Second}

	for _, streamPath := range []string{
		"/api/v1/approvals/stream",
		"/api/v1/jobs/" + strconv.FormatInt(job.ID, 10) + "/stream",
	} {
		req1, _ := http.NewRequest(http.MethodGet, baseURL+streamPath, nil)
		req1.Header.Set("Authorization", "Bearer "+token)
		resp1, err := hc.Do(req1)
		if err != nil {
			t.Fatalf("%s 1st stream: %v", streamPath, err)
		}
		defer func() { _ = resp1.Body.Close() }()
		if resp1.StatusCode != http.StatusOK {
			t.Fatalf("%s 1st stream status = %d, want 200", streamPath, resp1.StatusCode)
		}

		req2, _ := http.NewRequest(http.MethodGet, baseURL+streamPath, nil)
		req2.Header.Set("Authorization", "Bearer "+token)
		resp2, err := hc.Do(req2)
		if err != nil {
			t.Fatalf("%s 2nd stream: %v", streamPath, err)
		}
		defer func() { _ = resp2.Body.Close() }()
		if resp2.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("%s 2nd stream status = %d, want 503 (per-token cap 1)", streamPath, resp2.StatusCode)
		}
	}
}

func TestServeCommandStreamCapFlagsEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("integration")
	}
	dir := initForSource(t)
	t.Setenv("XDG_DATA_HOME", filepath.Dir(dir))
	t.Setenv(sandboxTierEnv, "disabled")

	st, err := store.Open(filepath.Join(dir, "exocomp.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	token, _, err := web.MintToken(context.Background(), st, "laptop", store.ScopeOperator, "", 0)
	if err != nil {
		_ = st.Close()
		t.Fatalf("mint token: %v", err)
	}
	job, err := st.CreateJob(context.Background(), store.NewJob{
		Runbook: "site.yml", Kind: executor.KindAnsible, Trigger: "manual",
	})
	if err == nil {
		err = st.TransitionJob(context.Background(), job.ID, store.StateQueued, store.StateAwaitingApproval)
	}
	if err == nil {
		_, err = st.CreateApproval(context.Background(), store.Approval{
			JobID:       job.ID,
			RequestedAt: time.Now().UTC(),
			ExpiresAt:   time.Now().UTC().Add(time.Hour),
			TokenHash:   "test-hash",
		})
	}
	_ = st.Close()
	if err != nil {
		t.Fatalf("create gated job: %v", err)
	}

	var outBuf syncBuffer
	cmd := newRootCmd()
	cmd.SetOut(&outBuf)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{
		"serve", "--port", "0", "--reload-interval", "0",
		"--web-addr", "127.0.0.1:0", "--web-insecure-http",
		"--max-job-streams", "2", "--max-job-streams-per-token", "1",
		"--max-approval-streams", "2", "--max-approval-streams-per-token", "1",
	})

	serveCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- cmd.ExecuteContext(serveCtx)
	}()

	var webBase string
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		for _, line := range strings.Split(outBuf.String(), "\n") {
			if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "web surface listening on "); ok {
				webBase = rest
				break
			}
		}
		if webBase != "" {
			break
		}
		select {
		case err := <-errCh:
			t.Fatalf("serve exited early: %v (out=%s)", err, outBuf.String())
		default:
		}
		time.Sleep(20 * time.Millisecond)
	}
	if webBase == "" {
		cancel()
		t.Fatalf("timed out waiting for web surface; out=%s", outBuf.String())
	}
	defer func() {
		cancel()
		if err := <-errCh; err != nil {
			t.Errorf("serve returned error: %v", err)
		}
	}()

	hc := &http.Client{Timeout: 3 * time.Second}
	for _, streamPath := range []string{
		"/api/v1/approvals/stream",
		"/api/v1/jobs/" + strconv.FormatInt(job.ID, 10) + "/stream",
	} {
		req1, _ := http.NewRequest(http.MethodGet, webBase+streamPath, nil)
		req1.Header.Set("Authorization", "Bearer "+token)
		resp1, err := hc.Do(req1)
		if err != nil {
			t.Fatalf("%s 1st stream: %v", streamPath, err)
		}
		defer func() { _ = resp1.Body.Close() }()
		if resp1.StatusCode != http.StatusOK {
			t.Fatalf("%s 1st stream status = %d, want 200", streamPath, resp1.StatusCode)
		}

		req2, _ := http.NewRequest(http.MethodGet, webBase+streamPath, nil)
		req2.Header.Set("Authorization", "Bearer "+token)
		resp2, err := hc.Do(req2)
		if err != nil {
			t.Fatalf("%s 2nd stream: %v", streamPath, err)
		}
		defer func() { _ = resp2.Body.Close() }()
		if resp2.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("%s 2nd stream status = %d, want 503", streamPath, resp2.StatusCode)
		}
	}
}
