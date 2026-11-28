package wire

import (
	"bytes"
	"encoding/json"

	"exocomp.dev/exocomp/internal/store"
)

// KindAuditList is the kind of an audit log listing.
const KindAuditList = "audit.list"

// AuditEntryView projects one append-only control-plane audit entry.
// Summary carries values-free metadata only; never secret values or tokens.
type AuditEntryView struct {
	ID           int64           `json:"id"`
	Ts           string          `json:"ts"`
	ActorKind    string          `json:"actor_kind,omitempty"`
	ActorName    string          `json:"actor_name,omitempty"`
	Face         string          `json:"face,omitempty"`
	Action       string          `json:"action"`
	ResourceKind string          `json:"resource_kind"`
	ResourceName string          `json:"resource_name,omitempty"`
	Summary      json.RawMessage `json:"summary,omitempty"`
}

// NewAuditEntryView projects one audit entry.
func NewAuditEntryView(e store.AuditEntry) AuditEntryView {
	v := AuditEntryView{
		ID:           e.ID,
		Ts:           rfc3339(e.Ts),
		ActorKind:    e.ActorKind,
		ActorName:    e.ActorName,
		Face:         e.Face,
		Action:       e.Action,
		ResourceKind: e.ResourceKind,
		ResourceName: e.ResourceName,
	}
	if e.SummaryJSON != "" {
		var buf bytes.Buffer
		if err := json.Compact(&buf, []byte(e.SummaryJSON)); err == nil && buf.Len() > 0 && buf.String() != "null" {
			v.Summary = buf.Bytes()
		}
	}
	return v
}

// NewAuditList projects audit entries in store order. A nil/empty slice still
// yields a non-nil slice so the wire envelope emits "data":[].
func NewAuditList(rows []store.AuditEntry) []AuditEntryView {
	out := make([]AuditEntryView, len(rows))
	for i, e := range rows {
		out[i] = NewAuditEntryView(e)
	}
	return out
}
