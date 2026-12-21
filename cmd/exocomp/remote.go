package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"exocomp.dev/exocomp/internal/client"
	"exocomp.dev/exocomp/internal/store"
	"exocomp.dev/exocomp/internal/web"
	"exocomp.dev/exocomp/internal/wire"
)

// This file is the client-mode seam. When a remote is selected (--remote,
// EXOCOMP_REMOTE, or the hosts.toml default; --local opts out), a read verb's
// RunE short-circuits into remoteClient and renders the daemon's wire projection
// instead of touching a local data dir. --output json re-emits the decoded view
// through wire.WriteSuccess, so remote bytes equal local bytes; text is rendered
// here from the same views. The WRITE half of the seam — the verbs that enqueue
// on the remote daemon and follow the job — lives in remotewrite.go.

// resolveRemoteEntry resolves the selected remote into its pinned hosts.toml
// entry. The bool is false in LOCAL mode (--local, or no remote configured at
// all); an error means a remote WAS selected but could not be resolved.
func resolveRemoteEntry(cmd *cobra.Command) (hostEntry, bool, error) {
	sel, err := selectRemote(cmd)
	if err != nil || !sel.active {
		return hostEntry{}, false, err
	}
	cfg, err := loadHostsConfig()
	if err != nil {
		return hostEntry{}, false, err
	}

	selector := sel.selector
	// An empty selector (`--remote=`) means the hosts.toml default.
	if selector == "" {
		if cfg.Default == "" {
			return hostEntry{}, false, errors.New("no default remote configured; pass --remote <endpoint> or run `exocomp login`")
		}
		selector = cfg.Default
	}

	entry, ok := cfg.Hosts[selector]
	if !ok {
		// Not a stored alias: maybe a raw endpoint that WAS pinned under some
		// alias. Match by endpoint so `--remote https://box:8443` works after a
		// login. An unpinned endpoint is refused — TOFU demands a login first.
		if e, found := entryByEndpoint(cfg, selector); found {
			entry = e
		} else {
			return hostEntry{}, false, fmt.Errorf(
				"remote %q is not pinned; run `exocomp login %s` first, or pass --local to run on this machine",
				selector, selector)
		}
	}
	return entry, true, nil
}

// remoteClient resolves the selected remote into a configured, pinned client.
// The bool is false in LOCAL mode (--local, or no remote configured at all) —
// the caller then runs its normal local path unchanged. An error means a remote
// WAS selected but could not be resolved (no default, not pinned, no token): the
// command fails rather than silently falling back to local, which would run an
// operator's intended-remote command against the wrong box.
func remoteClient(cmd *cobra.Command) (*client.Client, bool, error) {
	entry, ok, err := resolveRemoteEntry(cmd)
	if err != nil || !ok {
		return nil, false, err
	}
	token := resolveToken(cmd, entry)
	c, err := client.New(client.Config{Endpoint: entry.Endpoint, Fingerprint: entry.Fingerprint, Token: token})
	if err != nil {
		return nil, false, err
	}
	return c, true, nil
}

// remoteApproveClient resolves the selected remote for `approval decide`,
// preferring an approve-scoped credential before falling back to the operator
// slot: explicit --token > EXOCOMP_APPROVE_TOKEN > entry.ApproveToken >
// EXOCOMP_TOKEN > entry.Token.
func remoteApproveClient(cmd *cobra.Command) (*client.Client, bool, error) {
	entry, ok, err := resolveRemoteEntry(cmd)
	if err != nil || !ok {
		return nil, false, err
	}
	token, _ := resolveApproveToken(cmd, entry)
	c, err := client.New(client.Config{Endpoint: entry.Endpoint, Fingerprint: entry.Fingerprint, Token: token})
	if err != nil {
		return nil, false, err
	}
	return c, true, nil
}

// resolveApproveToken picks the bearer token for remote approval decisions in
// precedence order: --token > EXOCOMP_APPROVE_TOKEN > entry.ApproveToken >
// EXOCOMP_TOKEN > entry.Token. The bool is true when --token,
// EXOCOMP_APPROVE_TOKEN, or entry.ApproveToken supplied the credential.
func resolveApproveToken(cmd *cobra.Command, entry hostEntry) (string, bool) {
	if f := cmd.Flags().Lookup(tokenFlag); f != nil && f.Changed {
		return f.Value.String(), true
	}
	if env := strings.TrimSpace(os.Getenv(approveTokenEnv)); env != "" {
		return env, true
	}
	if strings.TrimSpace(entry.ApproveToken) != "" {
		return entry.ApproveToken, true
	}
	if env := strings.TrimSpace(os.Getenv(tokenEnv)); env != "" {
		return env, false
	}
	return entry.Token, false
}

// remoteSelection is where one invocation's command goes.
type remoteSelection struct {
	// active is true when the command goes to a remote daemon.
	active bool
	// selector is the alias or endpoint; empty with active means the hosts.toml
	// default (`--remote=`).
	selector string
	// fromDefault is true when the hosts.toml default chose the remote, with no
	// flag or environment naming one.
	fromDefault bool
}

// selectRemote decides whether a command goes to a remote daemon. Precedence:
// --local (this machine), then --remote, then EXOCOMP_REMOTE, then the hosts.toml
// default. With none of them the command is local. A hosts.toml that cannot be
// read is an error, not a silent local run: it may name a default.
func selectRemote(cmd *cobra.Command) (remoteSelection, error) {
	local := false
	if f := cmd.Flags().Lookup(localFlag); f != nil && f.Changed {
		local = f.Value.String() == "true"
	}
	if f := cmd.Flags().Lookup(remoteFlag); f != nil && f.Changed {
		if local {
			return remoteSelection{}, errors.New("pass --local or --remote, not both")
		}
		return remoteSelection{active: true, selector: f.Value.String()}, nil
	}
	if local {
		return remoteSelection{}, nil
	}
	if env := strings.TrimSpace(os.Getenv(remoteEnv)); env != "" {
		return remoteSelection{active: true, selector: env}, nil
	}
	cfg, err := loadHostsConfig()
	if err != nil {
		return remoteSelection{}, fmt.Errorf("%w; pass --local to run on this machine", err)
	}
	if cfg.Default != "" {
		return remoteSelection{active: true, selector: cfg.Default, fromDefault: true}, nil
	}
	return remoteSelection{}, nil
}

func cleanEndpoint(s string) string {
	return strings.TrimRight(strings.TrimSpace(s), "/")
}

// entryByEndpoint finds a pinned entry whose stored endpoint equals selector, so
// a raw endpoint on --remote resolves to the pin login recorded for it.
func entryByEndpoint(cfg hostsConfig, endpoint string) (hostEntry, bool) {
	norm := cleanEndpoint(endpoint)
	for _, e := range cfg.Hosts {
		if cleanEndpoint(e.Endpoint) == norm {
			return e, true
		}
	}
	return hostEntry{}, false
}

// remoteFail renders a remote error: on the JSON path it emits a wire error
// envelope, preserving an APIError's taxonomy code (which wire.ErrorFor cannot
// recover, since an APIError is not a store sentinel) so an agent still branches
// on code; on the text path it returns the error for cobra to print. Either way
// the error is returned so the process exits nonzero, matching the local paths.
func remoteFail(cmd *cobra.Command, mode string, err error) error {
	if isApprovalDecideCmd(cmd) {
		err = enrichApproveForbiddenError(cmd, err)
	}
	if mode != outputJSON {
		return err
	}
	cmd.SilenceErrors = true
	var apiErr *client.APIError
	if errors.As(err, &apiErr) {
		_ = wire.WriteErrorValue(cmd.OutOrStdout(),
			wire.Error{Code: apiErr.Code, Message: apiErr.Message, Hint: apiErr.Hint})
	} else {
		_ = wire.WriteError(cmd.OutOrStdout(), err)
	}
	return err
}

// fmtWireTS reformats an RFC3339 wire timestamp into the "2006-01-02 15:04:05Z"
// the local text renderers print, so remote text matches local text. An
// unparseable or empty value falls back to a dash / the raw string rather than
// erroring — text is a display aid, not a decision input.
func fmtWireTS(s string) string {
	if s == "" {
		return "-"
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC().Format("2006-01-02 15:04:05Z")
	}
	return s
}

func exitCodeLabelPtr(code *int) string {
	if code == nil {
		return "-"
	}
	return fmt.Sprintf("%d", *code)
}

// --- remote renderers: one per wired verb, mirroring the local text columns ---

func renderRemoteJobsList(cmd *cobra.Command, mode string, rows []wire.JobView) error {
	if mode == outputJSON {
		return emitJSON(cmd, wire.KindJobList, rows)
	}
	out := cmd.OutOrStdout()
	if len(rows) == 0 {
		_, _ = fmt.Fprintln(out, "no jobs")
		return nil
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "ID\tSTATE\tRUNBOOK\tSOURCE\tKIND\tTRIGGER\tEXIT\tQUEUED")
	for _, j := range rows {
		// The RUNBOOK column prints the raw stored value — the exact key
		// --runbook matches (rule: prefix included), matching the local list —
		// so a runbook read off a remote list is pasteable back into a filter
		// on the same box. The human rule name is the get detail's stripped line.
		_, _ = fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			j.ID, j.State, dashIfEmpty(j.Runbook), sourceFact(j.Source, j.Privileged), dashIfEmpty(j.Kind),
			dashIfEmpty(j.Trigger), exitCodeLabelPtr(j.ExitCode), fmtWireTS(j.QueuedAt))
	}
	return w.Flush()
}

func renderRemoteJobGet(cmd *cobra.Command, mode string, j wire.JobView) error {
	if mode == outputJSON {
		return emitJSON(cmd, wire.KindJob, j)
	}
	out := cmd.OutOrStdout()
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintf(w, "id\t%d\n", j.ID)
	_, _ = fmt.Fprintf(w, "state\t%s\n", j.State)
	if j.Progress != nil && (j.Progress.Play != "" || j.Progress.Task != "") {
		var parts []string
		if j.Progress.Play != "" {
			parts = append(parts, fmt.Sprintf("PLAY [%s]", j.Progress.Play))
		}
		if j.Progress.Task != "" {
			parts = append(parts, fmt.Sprintf("TASK [%s]", j.Progress.Task))
		}
		if j.Progress.ElapsedSeconds > 0 {
			parts = append(parts, fmt.Sprintf("%.1fs elapsed", j.Progress.ElapsedSeconds))
		}
		_, _ = fmt.Fprintf(w, "progress\t%s\n", strings.Join(parts, " · "))
	}
	_, _ = fmt.Fprintf(w, "runbook\t%s\n", dashIfEmpty(web.RunbookLabel(j.Runbook)))
	_, _ = fmt.Fprintf(w, "runbook (raw)\t%s\n", dashIfEmpty(j.Runbook))
	_, _ = fmt.Fprintf(w, "source\t%s\n", dashIfEmpty(j.Source))
	if j.Privileged {
		_, _ = fmt.Fprintf(w, "privileged\t%s\n", privilegedLine)
	}
	_, _ = fmt.Fprintf(w, "kind\t%s\n", dashIfEmpty(j.Kind))
	_, _ = fmt.Fprintf(w, "trigger\t%s\n", dashIfEmpty(j.Trigger))
	_, _ = fmt.Fprintf(w, "exit\t%s\n", exitCodeLabelPtr(j.ExitCode))
	_, _ = fmt.Fprintf(w, "queued\t%s\n", fmtWireTS(j.QueuedAt))
	return w.Flush()
}

func renderRemoteJobEvents(cmd *cobra.Command, mode string, rows []wire.JobEventView) error {
	if mode == outputJSON {
		return emitJSON(cmd, wire.KindJobEvents, rows)
	}
	out := cmd.OutOrStdout()
	if len(rows) == 0 {
		_, _ = fmt.Fprintln(out, "no events")
		return nil
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "SEQ\tTS\tLEVEL\tMSG")
	for _, e := range rows {
		_, _ = fmt.Fprintf(w, "%d\t%s\t%s\t%s\n", e.Seq, fmtWireTS(e.Ts), e.Level, e.Msg)
	}
	return w.Flush()
}

func renderRemoteWorkspaces(cmd *cobra.Command, mode string, rows []wire.WorkspaceView) error {
	if mode == outputJSON {
		return emitJSON(cmd, wire.KindWorkspaceList, rows)
	}
	out := cmd.OutOrStdout()
	if len(rows) == 0 {
		_, _ = fmt.Fprintln(out, "no workspaces")
		return nil
	}
	for _, ws := range rows {
		_, _ = fmt.Fprintf(out, "%-20s serial %-6d %s\n", ws.Name, ws.Serial, ws.TofuDir)
	}
	return nil
}

func renderRemoteSources(cmd *cobra.Command, mode string, rows []wire.SourceView) error {
	if mode == outputJSON {
		return emitJSON(cmd, wire.KindSourceList, rows)
	}
	out := cmd.OutOrStdout()
	if len(rows) == 0 {
		_, _ = fmt.Fprintln(out, "no sources")
		return nil
	}
	for _, s := range rows {
		pin := s.Ref
		if s.Kind == store.SourceGit && pin == "" {
			pin = "default"
		}
		if s.LastSyncSHA != "" {
			pin = fmt.Sprintf("%s@%s", pin, short(s.LastSyncSHA))
		}
		flags := ""
		if s.Kind == store.SourceGit && !s.AutoSync {
			flags += " no-auto-sync"
		}
		if s.Signed {
			flags += " signed"
		}
		if !s.Enabled {
			flags += " disabled"
		}
		_, _ = fmt.Fprintf(out, "%-20s %-9s %-8s %s%s\n", s.Name, s.Kind, pin, s.URI, flags)
	}
	return nil
}

func renderRemoteApprovals(cmd *cobra.Command, mode string, rows []wire.ApprovalView) error {
	if mode == outputJSON {
		return emitJSON(cmd, wire.KindApprovalList, rows)
	}
	out := cmd.OutOrStdout()
	if len(rows) == 0 {
		_, _ = fmt.Fprintln(out, "nothing is waiting on you")
		return nil
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	// The remote list omits the local RUNBOOK column: it is a second per-row
	// GetJob the read API does not fold in, and rendering here does not add a store
	// round-trip the daemon did not already make.
	_, _ = fmt.Fprintln(w, "ID\tSTATE\tJOB\tWORKSPACE\tPLAN SERIAL\tEXPIRES\tVIA")
	for _, a := range rows {
		serial := "-"
		if a.PlanSerial > 0 {
			serial = fmt.Sprintf("%d", a.PlanSerial)
		}
		_, _ = fmt.Fprintf(w, "%d\t%s\t%d\t%s\t%s\t%s\t%s\n",
			a.ID, a.State, a.JobID, dashIfEmpty(a.Workspace), serial,
			fmtWireTS(a.ExpiresAt), dashIfEmpty(a.DecidedVia))
	}
	return w.Flush()
}

func renderRemoteHealth(cmd *cobra.Command, mode string, view wire.HealthView) error {
	if mode == outputJSON {
		return emitJSON(cmd, wire.KindDoctor, view)
	}
	out := cmd.OutOrStdout()
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	for _, e := range view {
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\n", strings.ToUpper(e.Status), e.Name, e.Detail)
	}
	return w.Flush()
}
