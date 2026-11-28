package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"

	"exocomp.dev/exocomp/internal/store"
)

// AuditInput describes one values-free control-plane audit event.
// Summary holds safe metadata only (counts, names, scopes, kinds) — never
// secret values, tokens, ciphertexts, private keys, or shell argvs
// (AGENTS.md invariant 4).
type AuditInput struct {
	Actor        Actor
	Action       string
	ResourceKind string
	ResourceName string
	Summary      map[string]any
}

var bannedAuditSummaryKeys = map[string]bool{
	"value":           true,
	"token":           true,
	"private_key":     true,
	"public_key":      true,
	"ciphertext":      true,
	"nonce":           true,
	"aad":             true,
	"hash":            true,
	"password":        true,
	"allowed_signers": true,
	"argv":            true,
}

var auditTokenPattern = regexp.MustCompile(`\bexo_[0-9]+_[A-Za-z0-9_-]{8,}`)

// RecordAudit persists one append-only audit entry through the store.
// Errors are returned rather than swallowed so audit write failures surface to
// callers; the preceding state mutation and audit append remain two separate
// writes rather than one shared transaction.
func (s *Service) RecordAudit(ctx context.Context, in AuditInput) error {
	kind := in.Actor.Kind
	if kind == "" {
		kind = ActorKindLocal
	}
	face := in.Actor.Face
	if face == "" {
		if kind == ActorKindLocal {
			face = "cli"
		} else {
			face = "api"
		}
	}

	var summaryJSON string
	if len(in.Summary) > 0 {
		if err := validateAuditSummary(in.Summary); err != nil {
			return fmt.Errorf("service: record audit: %w", err)
		}
		b, err := json.Marshal(in.Summary)
		if err != nil {
			return fmt.Errorf("service: marshal audit summary: %w", err)
		}
		summaryJSON = string(b)
	}

	if _, err := s.store.AppendAudit(ctx, store.AuditEntry{
		Ts:           s.now().UTC(),
		ActorKind:    kind,
		ActorName:    in.Actor.Name,
		Face:         face,
		Action:       in.Action,
		ResourceKind: in.ResourceKind,
		ResourceName: in.ResourceName,
		SummaryJSON:  summaryJSON,
	}); err != nil {
		return fmt.Errorf("service: record audit: %w", err)
	}
	return nil
}

func validateAuditSummary(m map[string]any) error {
	for k, v := range m {
		if bannedAuditSummaryKeys[strings.ToLower(k)] {
			return fmt.Errorf("summary key %q is not permitted in audit entries", k)
		}
		if err := validateAuditValue(v); err != nil {
			return err
		}
	}
	return nil
}

func validateAuditValue(v any) error {
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		if strings.Contains(x, "-----BEGIN ") || auditTokenPattern.MatchString(x) {
			return errors.New("summary carries secret-shaped material")
		}
		return nil
	case bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return nil
	case float32:
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return errors.New("summary carries non-finite number")
		}
		return nil
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return errors.New("summary carries non-finite number")
		}
		return nil
	case []int:
		return nil
	case map[string]any:
		return validateAuditSummary(x)
	case map[string]string:
		for k, item := range x {
			if bannedAuditSummaryKeys[strings.ToLower(k)] {
				return fmt.Errorf("summary key %q is not permitted in audit entries", k)
			}
			if err := validateAuditValue(item); err != nil {
				return err
			}
		}
		return nil
	case []string:
		for _, item := range x {
			if err := validateAuditValue(item); err != nil {
				return err
			}
		}
		return nil
	case []any:
		for _, item := range x {
			if err := validateAuditValue(item); err != nil {
				return err
			}
		}
		return nil
	default:
		return fmt.Errorf("summary value type %T is not permitted in audit entries", v)
	}
}
