package chatapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/pii"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// hashedMessage fixes the form that promptHash hashes. provider.Message has no JSON
// tags, so renaming one of its fields would otherwise change every hash.
type hashedMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
	Name    string `json:"name,omitempty"`
}

// promptHash returns the SHA-256 of the messages as sent to the provider (LGW-31). Called
// after the PII policy, so on a cloud model with redaction the hash covers the
// placeholders, never the values they replaced.
func promptHash(msgs []provider.Message) []byte {
	hm := make([]hashedMessage, len(msgs))
	for i, m := range msgs {
		hm[i] = hashedMessage{Role: m.Role, Content: m.Content, Name: m.Name}
	}
	// Strings and a slice of a fixed struct always marshal.
	b, _ := json.Marshal(hm) //nolint:errchkjson // see above
	sum := sha256.Sum256(b)
	return sum[:]
}

// auditEvent is the audit row of a provider attempt; the usage row gets the same outcome.
func auditEvent(a attempt, outcome, errorCode string) store.AuditEvent {
	return store.AuditEvent{
		WorkspaceID:   a.principal.WorkspaceID,
		ApplicationID: uuid.NullUUID{UUID: a.principal.ApplicationID, Valid: true},
		RequestID:     a.requestID,
		Operation:     Operation,
		ModelAlias:    a.route.Entry.Alias,
		Locality:      locality(a.route.Entry),
		Provider:      a.route.Entry.Provider,
		Model:         a.route.Entry.ProviderModel,
		Attempt:       1,
		PIIMode:       auditPIIMode(a.principal.PIIMode),
		Outcome:       outcome,
		ErrorCode:     errorCode,
		PromptSHA256:  a.promptHash,
	}
}

// auditPIIMode is the mode the handler enforces: applyPIIPolicy treats a mode it does not
// know as redact, so the audit row says redact too. Recording the unknown value instead
// would break the table CHECK, and RecordAttempt would then lose the usage row as well.
func auditPIIMode(m pii.Mode) pii.Mode {
	if _, err := pii.ParseMode(string(m)); err != nil {
		return pii.ModeRedact
	}
	return m
}

// locality is the entry's locality, with the catalog's empty default spelled out.
func locality(e catalog.Entry) string {
	if e.Cloud() {
		return catalog.LocalityCloud
	}
	return catalog.LocalityLocal
}

// recordBlocked stores the audit event of a request that a policy refused before any
// provider attempt: no usage row, no attempt, no prompt hash. Like record, it outlives
// the request, and a failed insert does not change the response already sent.
func (h *Handler) recordBlocked(ctx context.Context, principal store.Principal, route provider.Route,
	errorCode string,
) {
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), usageWriteTimeout)
	defer cancel()
	reqID := requestid.FromContext(ctx)
	err := h.recorder.InsertAuditEvent(wctx, store.AuditEvent{
		WorkspaceID:   principal.WorkspaceID,
		ApplicationID: uuid.NullUUID{UUID: principal.ApplicationID, Valid: true},
		RequestID:     reqID,
		Operation:     Operation,
		ModelAlias:    route.Entry.Alias,
		Locality:      locality(route.Entry),
		Provider:      route.Entry.Provider,
		Model:         route.Entry.ProviderModel,
		PIIMode:       auditPIIMode(principal.PIIMode),
		Outcome:       store.OutcomeBlocked,
		ErrorCode:     errorCode,
	})
	if err != nil {
		h.logger.ErrorContext(ctx, "audit event not recorded", "request_id", reqID, "error", err)
	}
}
