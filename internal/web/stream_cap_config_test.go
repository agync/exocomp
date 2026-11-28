package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"exocomp.dev/exocomp/internal/queue"
	"exocomp.dev/exocomp/internal/store"
)

type stubStreamCapDeriver struct{}

func (stubStreamCapDeriver) Derive(_, _ string) []byte {
	return []byte("0123456789abcdef0123456789abcdef")
}
func (stubStreamCapDeriver) Kit() (string, error) { return "", nil }

func openStreamCapStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "exocomp.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestStreamCapConfigDefaultsAndValidation(t *testing.T) {
	st := openStreamCapStore(t)

	srv, err := New(Options{Store: st, Deriver: stubStreamCapDeriver{}})
	if err != nil {
		t.Fatalf("web.New with default caps: %v", err)
	}
	if srv.maxJobStreams != 8 || srv.maxJobStreamsPerToken != 4 ||
		srv.maxApprovalStreams != 8 || srv.maxApprovalStreamsPerToken != 4 {
		t.Fatalf("default caps = (job=%d/%d, approval=%d/%d), want (8/4, 8/4)",
			srv.maxJobStreams, srv.maxJobStreamsPerToken,
			srv.maxApprovalStreams, srv.maxApprovalStreamsPerToken)
	}

	// Lowered total with unset per-token clamps default per-token down to total.
	srvLowered, err := New(Options{Store: st, Deriver: stubStreamCapDeriver{}, MaxJobStreams: 2, MaxApprovalStreams: 3})
	if err != nil {
		t.Fatalf("web.New with lowered totals: %v", err)
	}
	if srvLowered.maxJobStreams != 2 || srvLowered.maxJobStreamsPerToken != 2 ||
		srvLowered.maxApprovalStreams != 3 || srvLowered.maxApprovalStreamsPerToken != 3 {
		t.Fatalf("lowered caps = (job=%d/%d, approval=%d/%d), want (2/2, 3/3)",
			srvLowered.maxJobStreams, srvLowered.maxJobStreamsPerToken,
			srvLowered.maxApprovalStreams, srvLowered.maxApprovalStreamsPerToken)
	}

	badCases := []struct {
		name string
		opts Options
	}{
		{"negative job total", Options{MaxJobStreams: -1}},
		{"negative job per-token", Options{MaxJobStreamsPerToken: -1}},
		{"negative approval total", Options{MaxApprovalStreams: -1}},
		{"negative approval per-token", Options{MaxApprovalStreamsPerToken: -1}},
		{"excessive job total", Options{MaxJobStreams: 1025}},
		{"excessive job per-token", Options{MaxJobStreams: 1024, MaxJobStreamsPerToken: 1025}},
		{"excessive approval total", Options{MaxApprovalStreams: 1025}},
		{"excessive approval per-token", Options{MaxApprovalStreams: 1024, MaxApprovalStreamsPerToken: 1025}},
		{"job per-token exceeds explicit total", Options{MaxJobStreams: 2, MaxJobStreamsPerToken: 3}},
		{"job per-token exceeds default total", Options{MaxJobStreamsPerToken: 9}},
		{"approval per-token exceeds explicit total", Options{MaxApprovalStreams: 2, MaxApprovalStreamsPerToken: 3}},
		{"approval per-token exceeds default total", Options{MaxApprovalStreamsPerToken: 9}},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			opts := tc.opts
			opts.Store = st
			opts.Deriver = stubStreamCapDeriver{}
			if _, err := New(opts); err == nil {
				t.Fatalf("web.New(%+v) succeeded, want validation error", tc.opts)
			}
		})
	}
}

func TestStreamCapConfigLoweredJobAndApprovalCaps(t *testing.T) {
	h := newHarness(t)
	srv, err := New(Options{
		Store: h.store, Deriver: h.env, Decider: h.engine, Engine: h.engine, Plans: h.env, Sealer: h.env,
		DataDir: h.dir, MaxJobStreams: 2, MaxJobStreamsPerToken: 1,
		MaxApprovalStreams: 2, MaxApprovalStreamsPerToken: 1,
	})
	if err != nil {
		t.Fatalf("web.New lowered caps: %v", err)
	}
	defer srv.StopStreams()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	job, err := h.queue.EnqueueGated(context.Background(), queue.Spec{
		Runbook: "deploy-app", Kind: "shell", Trigger: "manual", Argv: []string{"/bin/true"},
	})
	if err != nil {
		t.Fatalf("EnqueueGated: %v", err)
	}

	tokA := h.mint(t, "a", "operator")
	tokB := h.mint(t, "b", "operator")
	tokC := h.mint(t, "c", "operator")
	clientA := login(t, ts.URL, tokA)
	clientB := login(t, ts.URL, tokB)
	clientC := login(t, ts.URL, tokC)

	jobURL := ts.URL + "/jobs/" + itoa64(job.ID) + "/stream"
	a1 := openNStreams(t, func() (*http.Response, error) { return clientA.Get(jobURL) }, 1, "a job")
	defer closeAll(a1)

	// Per-token cap 1 refuses second stream for A.
	resp, err := clientA.Get(jobURL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("A 2nd job stream = %d, want 503", resp.StatusCode)
	}

	// Token B takes the 2nd global slot; token C hits total cap 2.
	b1 := openNStreams(t, func() (*http.Response, error) { return clientB.Get(jobURL) }, 1, "b job")
	defer closeAll(b1)
	resp, err = clientC.Get(jobURL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("C job stream over lowered total 2 = %d, want 503", resp.StatusCode)
	}

	// Lowered approvals caps: 1 per token, 2 total.
	appURL := ts.URL + "/approvals/stream"
	aa1 := openNStreams(t, func() (*http.Response, error) { return clientA.Get(appURL) }, 1, "a approval")
	defer closeAll(aa1)

	resp, err = clientA.Get(appURL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("A 2nd approval stream = %d, want 503", resp.StatusCode)
	}

	ab1 := openNStreams(t, func() (*http.Response, error) { return clientB.Get(appURL) }, 1, "b approval")
	defer closeAll(ab1)
	resp, err = clientC.Get(appURL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("C approval stream over lowered total 2 = %d, want 503", resp.StatusCode)
	}
}

func TestStreamCapConfigRaisedJobAndApprovalCaps(t *testing.T) {
	h := newHarness(t)
	srv, err := New(Options{
		Store: h.store, Deriver: h.env, Decider: h.engine, Engine: h.engine, Plans: h.env, Sealer: h.env,
		DataDir: h.dir, MaxJobStreams: 12, MaxJobStreamsPerToken: 6,
		MaxApprovalStreams: 12, MaxApprovalStreamsPerToken: 6,
	})
	if err != nil {
		t.Fatalf("web.New raised caps: %v", err)
	}
	defer srv.StopStreams()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	job, err := h.queue.EnqueueGated(context.Background(), queue.Spec{
		Runbook: "deploy-app", Kind: "shell", Trigger: "manual", Argv: []string{"/bin/true"},
	})
	if err != nil {
		t.Fatalf("EnqueueGated: %v", err)
	}

	clientA := login(t, ts.URL, h.mint(t, "a", "operator"))
	clientB := login(t, ts.URL, h.mint(t, "b", "operator"))
	clientC := login(t, ts.URL, h.mint(t, "c", "operator"))

	// Raised job caps: 6 per token (> default 4) and 12 total (> default 8).
	jobURL := ts.URL + "/jobs/" + itoa64(job.ID) + "/stream"
	aJobs := openNStreams(t, func() (*http.Response, error) { return clientA.Get(jobURL) }, 6, "a raised job")
	defer closeAll(aJobs)

	resp, err := clientA.Get(jobURL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("A 7th job stream = %d, want 503", resp.StatusCode)
	}

	bJobs := openNStreams(t, func() (*http.Response, error) { return clientB.Get(jobURL) }, 6, "b raised job")
	defer closeAll(bJobs)

	resp, err = clientC.Get(jobURL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("C 13th job stream = %d, want 503", resp.StatusCode)
	}

	// Raised approvals caps: 6 per token and 12 total.
	appURL := ts.URL + "/approvals/stream"
	aApps := openNStreams(t, func() (*http.Response, error) { return clientA.Get(appURL) }, 6, "a raised approval")
	defer closeAll(aApps)

	resp, err = clientA.Get(appURL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("A 7th approval stream = %d, want 503", resp.StatusCode)
	}

	bApps := openNStreams(t, func() (*http.Response, error) { return clientB.Get(appURL) }, 6, "b raised approval")
	defer closeAll(bApps)

	resp, err = clientC.Get(appURL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("C 13th approval stream = %d, want 503", resp.StatusCode)
	}
}
