package web

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"exocomp.dev/exocomp/internal/service"
	"exocomp.dev/exocomp/internal/store"
	"exocomp.dev/exocomp/internal/wire"
)

const defaultAuditLimit = 50

// apiAudit lists control-plane audit entries newest first with optional
// filters matching the CLI (`since`, `until`, `action`, `resource`, `cursor`, `limit`).
func (s *Server) apiAudit(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	now := s.now().UTC()
	since, err := parseAuditTimeParam(q.Get("since"), now)
	if err != nil {
		s.badRequest(w, "since "+err.Error())
		return
	}
	until, err := parseAuditTimeParam(q.Get("until"), now)
	if err != nil {
		s.badRequest(w, "until "+err.Error())
		return
	}
	beforeTs, beforeID, err := parseAuditCursorParam(q.Get("cursor"))
	if err != nil {
		s.badRequest(w, "cursor "+err.Error())
		return
	}
	limit := defaultAuditLimit
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			s.badRequest(w, "limit must be a non-negative integer")
			return
		}
		limit = n
	}

	rows, err := s.store.ListAudit(r.Context(), store.AuditFilter{
		Since:        since,
		Until:        until,
		Action:       q.Get("action"),
		ResourceKind: q.Get("resource"),
		BeforeTs:     beforeTs,
		BeforeID:     beforeID,
		Limit:        limit,
	})
	if err != nil {
		s.apiFail(w, err)
		return
	}
	s.apiSuccess(w, wire.KindAuditList, wire.NewAuditList(rows))
}

func parseAuditCursorParam(raw string) (time.Time, int64, error) {
	if raw == "" {
		return time.Time{}, 0, nil
	}
	tsPart, idPart, ok := strings.Cut(raw, ":")
	if !ok {
		return time.Time{}, 0, errors.New("must be <unix_ms>:<id>")
	}
	tsMs, err := strconv.ParseInt(tsPart, 10, 64)
	if err != nil || tsMs < 0 {
		return time.Time{}, 0, errors.New("must start with a non-negative millisecond timestamp")
	}
	id, err := strconv.ParseInt(idPart, 10, 64)
	if err != nil || id <= 0 {
		return time.Time{}, 0, errors.New("must end with a positive entry id")
	}
	return time.UnixMilli(tsMs).UTC(), id, nil
}

func parseAuditTimeParam(raw string, now time.Time) (time.Time, error) {
	if raw == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC(), nil
	}
	if d, err := time.ParseDuration(raw); err == nil {
		if d <= 0 {
			return time.Time{}, errors.New("must be a positive duration or an RFC3339 timestamp")
		}
		return now.Add(-d), nil
	}
	return time.Time{}, errors.New("must be an RFC3339 timestamp or positive Go duration")
}

func (s *Server) recordAPIAudit(r *http.Request, action, resourceKind, resourceName string, summary map[string]any) error {
	return s.service().RecordAudit(r.Context(), service.AuditInput{
		Actor:        actorFromRequest(r),
		Action:       action,
		ResourceKind: resourceKind,
		ResourceName: resourceName,
		Summary:      summary,
	})
}
