package client

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"time"

	"exocomp.dev/exocomp/internal/wire"
)

const defaultAuditPageSize = 500

// AuditFilter mirrors the query parameters GET /api/v1/audit accepts.
// All asks for every matching entry (explicit limit=0); without it a zero
// Limit leaves the daemon's default limit. Cursor (<unix_ms>:<id>) pages
// older entries strictly after the preceding page's last row.
type AuditFilter struct {
	Since        time.Time
	Until        time.Time
	Action       string
	ResourceKind string
	Cursor       string
	Limit        int
	All          bool
}

func (f AuditFilter) query() url.Values {
	q := url.Values{}
	if !f.Since.IsZero() {
		q.Set("since", f.Since.UTC().Format(time.RFC3339Nano))
	}
	if !f.Until.IsZero() {
		q.Set("until", f.Until.UTC().Format(time.RFC3339Nano))
	}
	if f.Action != "" {
		q.Set("action", f.Action)
	}
	if f.ResourceKind != "" {
		q.Set("resource", f.ResourceKind)
	}
	if f.Cursor != "" {
		q.Set("cursor", f.Cursor)
	}
	if f.Limit > 0 {
		q.Set("limit", strconv.Itoa(f.Limit))
	} else if f.All {
		q.Set("limit", "0")
	}
	return q
}

// ListAudit returns control-plane audit entries, newest first.
func (c *Client) ListAudit(ctx context.Context, f AuditFilter) ([]wire.AuditEntryView, error) {
	var out []wire.AuditEntryView
	if err := c.get(ctx, "/api/v1/audit", f.query(), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListAllAudit returns every matching audit entry using bounded cursor pages so
// large retained logs do not trip the client's HTTP response body ceiling.
func (c *Client) ListAllAudit(ctx context.Context, f AuditFilter) ([]wire.AuditEntryView, error) {
	return c.listAllAuditPaged(ctx, f, defaultAuditPageSize)
}

func (c *Client) listAllAuditPaged(ctx context.Context, f AuditFilter, pageSize int) ([]wire.AuditEntryView, error) {
	if pageSize <= 0 {
		pageSize = defaultAuditPageSize
	}
	var (
		all        []wire.AuditEntryView
		prevCursor = f.Cursor
	)
	for {
		req := f
		req.Limit = pageSize
		req.All = false
		req.Cursor = prevCursor
		page, err := c.ListAudit(ctx, req)
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if len(page) < pageSize {
			return all, nil
		}
		last := page[len(page)-1]
		ts, err := time.Parse(time.RFC3339Nano, last.Ts)
		if err != nil {
			return nil, fmt.Errorf("client: parse audit cursor timestamp %q: %w", last.Ts, err)
		}
		next := fmt.Sprintf("%d:%d", ts.UTC().UnixMilli(), last.ID)
		if next == prevCursor {
			return nil, errors.New("client: audit pagination cursor did not advance")
		}
		prevCursor = next
	}
}
