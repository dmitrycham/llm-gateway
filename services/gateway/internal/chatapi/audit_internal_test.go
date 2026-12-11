package chatapi

import (
	"fmt"
	"testing"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/pii"
)

// auditPIIMode records the mode the handler enforces: a valid mode as it is, and anything
// else as redact, which applyPIIPolicy applies to a mode it does not know.
func TestAuditPIIMode(t *testing.T) {
	cases := map[pii.Mode]pii.Mode{
		pii.ModeOff:    pii.ModeOff,
		pii.ModeRedact: pii.ModeRedact,
		pii.ModeBlock:  pii.ModeBlock,
		"":             pii.ModeRedact,
		"strict":       pii.ModeRedact,
		"OFF":          pii.ModeRedact,
		"Block":        pii.ModeRedact,
	}
	for in, want := range cases {
		t.Run(fmt.Sprintf("%q", in), func(t *testing.T) {
			got := auditPIIMode(in)
			if got != want {
				t.Errorf("auditPIIMode(%q) = %q, want %q", in, got, want)
			}
			// Whatever the input, the result passes the pii_mode CHECK.
			if _, err := pii.ParseMode(string(got)); err != nil {
				t.Errorf("auditPIIMode(%q) = %q, which the pii_mode CHECK rejects", in, got)
			}
		})
	}
}
