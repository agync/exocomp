package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"exocomp.dev/exocomp/internal/client"
	"exocomp.dev/exocomp/internal/store"
	"exocomp.dev/exocomp/internal/wire"
)

func init() {
	registerCommand(newAuditCmd)
	remoteCapable["audit list"] = true
	remoteCapable["audit export"] = true
}

const defaultAuditListLimit = 50

func newAuditCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "audit",
		Short: "Inspect and export control-plane audit entries",
		Long: "Control-plane mutations (tokens, secrets, sources, schedules, rules, " +
			"silences, mutes, checks, netgroups) record append-only, values-free " +
			"audit entries naming who acted and over which surface.",
	}
	cmd.AddCommand(newAuditListCmd(), newAuditExportCmd())
	return cmd
}

type auditQueryFlags struct {
	since    string
	until    string
	action   string
	resource string
	limit    int
}

func bindAuditFilterFlags(cmd *cobra.Command, f *auditQueryFlags, defaultLimit int) {
	cmd.Flags().StringVar(&f.since, "since", "", "include entries at or after this RFC3339 timestamp or Go duration ago (e.g. 24h)")
	cmd.Flags().StringVar(&f.until, "until", "", "include entries at or before this RFC3339 timestamp or Go duration ago")
	cmd.Flags().StringVar(&f.action, "action", "", "filter by action (e.g. create, update, delete, rotate, revoke)")
	cmd.Flags().StringVar(&f.resource, "resource", "", "filter by resource kind (e.g. token, secret, source, schedule, rule)")
	cmd.Flags().IntVar(&f.limit, "limit", defaultLimit, "how many entries to return (0: all)")
}

func (f auditQueryFlags) resolve(now time.Time) (since, until time.Time, err error) {
	if f.limit < 0 {
		return time.Time{}, time.Time{}, errors.New("--limit must be a non-negative integer")
	}
	if since, err = parseAuditTimeFlag("since", f.since, now); err != nil {
		return time.Time{}, time.Time{}, err
	}
	if until, err = parseAuditTimeFlag("until", f.until, now); err != nil {
		return time.Time{}, time.Time{}, err
	}
	return since, until, nil
}

func parseAuditTimeFlag(name, raw string, now time.Time) (time.Time, error) {
	if raw == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC(), nil
	}
	if d, err := time.ParseDuration(raw); err == nil {
		if d <= 0 {
			return time.Time{}, fmt.Errorf("--%s must be a positive duration or an RFC3339 timestamp", name)
		}
		return now.UTC().Add(-d), nil
	}
	return time.Time{}, fmt.Errorf("--%s %q must be an RFC3339 timestamp or positive Go duration", name, raw)
}

func fetchAuditViews(cmd *cobra.Command, mode string, f auditQueryFlags) ([]wire.AuditEntryView, error) {
	since, until, err := f.resolve(time.Now().UTC())
	if err != nil {
		return nil, err
	}
	if rc, ok, err := remoteClient(cmd); err != nil {
		return nil, err
	} else if ok {
		filter := client.AuditFilter{
			Since:        since,
			Until:        until,
			Action:       f.action,
			ResourceKind: f.resource,
			Limit:        f.limit,
		}
		var (
			views []wire.AuditEntryView
			cerr  error
		)
		if f.limit <= 0 {
			views, cerr = rc.ListAllAudit(cmd.Context(), filter)
		} else {
			views, cerr = rc.ListAudit(cmd.Context(), filter)
		}
		if cerr != nil {
			return nil, remoteFail(cmd, mode, cerr)
		}
		return views, nil
	}

	st, err := openStore()
	if err != nil {
		return nil, err
	}
	defer func() { _ = st.Close() }()

	rows, err := st.ListAudit(cmd.Context(), store.AuditFilter{
		Since:        since,
		Until:        until,
		Action:       f.action,
		ResourceKind: f.resource,
		Limit:        f.limit,
	})
	if err != nil {
		return nil, err
	}
	return wire.NewAuditList(rows), nil
}

func newAuditListCmd() *cobra.Command {
	var f auditQueryFlags

	cmd := &cobra.Command{
		Use:     "list",
		Short:   "List control-plane audit entries, newest first",
		Example: "exocomp audit list --resource secret --output json",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			mode, err := outputMode(cmd)
			if err != nil {
				return err
			}
			views, err := fetchAuditViews(cmd, mode, f)
			if err != nil {
				return err
			}
			if mode == outputJSON {
				return emitJSON(cmd, wire.KindAuditList, views)
			}
			out := cmd.OutOrStdout()
			if len(views) == 0 {
				_, _ = fmt.Fprintln(out, "no audit entries")
				return nil
			}
			w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			_, _ = fmt.Fprintln(w, "ID\tTIME\tACTOR\tFACE\tACTION\tRESOURCE\tSUMMARY")
			for _, v := range views {
				_, _ = fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%s\n",
					v.ID, fmtWireTS(v.Ts),
					sanitizeAuditCell(auditActorLabel(v)),
					sanitizeAuditCell(dashIfEmpty(v.Face)),
					sanitizeAuditCell(v.Action),
					sanitizeAuditCell(auditResourceLabel(v)),
					sanitizeAuditCell(dashIfEmpty(string(v.Summary))))
			}
			return w.Flush()
		},
	}
	bindAuditFilterFlags(cmd, &f, defaultAuditListLimit)
	return cmd
}

func newAuditExportCmd() *cobra.Command {
	var (
		f      auditQueryFlags
		format string
	)

	cmd := &cobra.Command{
		Use:     "export",
		Short:   "Export control-plane audit entries as JSONL",
		Example: "exocomp audit export --format jsonl --since 24h > audit.jsonl",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if format != "jsonl" {
				return fmt.Errorf("audit export: --format must be jsonl, not %q", format)
			}
			mode, err := outputMode(cmd)
			if err != nil {
				return err
			}
			views, err := fetchAuditViews(cmd, mode, f)
			if err != nil {
				return err
			}
			enc := json.NewEncoder(cmd.OutOrStdout())
			for _, v := range views {
				if err := enc.Encode(v); err != nil {
					return err
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&format, "format", "jsonl", "export format: jsonl")
	bindAuditFilterFlags(cmd, &f, 0)
	return cmd
}

func auditActorLabel(v wire.AuditEntryView) string {
	switch {
	case v.ActorKind != "" && v.ActorName != "":
		return v.ActorKind + " " + v.ActorName
	case v.ActorKind != "":
		return v.ActorKind
	case v.ActorName != "":
		return v.ActorName
	default:
		return "-"
	}
}

func auditResourceLabel(v wire.AuditEntryView) string {
	if v.ResourceName == "" {
		return v.ResourceKind
	}
	return v.ResourceKind + "/" + v.ResourceName
}

func sanitizeAuditCell(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r < 0x20 || r == 0x7f:
			_, _ = fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
