package config

import (
	"strings"
	"testing"
)

func TestAgentAuditDurable_OnlyRequiredIsAccepted(t *testing.T) {
	base := func(extra string) string {
		return "provider: aws\nconfig:\n  region: us-east-1\nagent:\n" + extra
	}
	for _, tc := range []struct {
		name, extra string
		wantErr     bool
	}{
		{"omitted", "  cache: true\n", false},
		{"required", "  audit:\n    durable: required\n", false},
		{"best_effort is not implemented", "  audit:\n    durable: best_effort\n", true},
		{"unknown", "  audit:\n    durable: maybe\n", true},
		{"wrong case", "  audit:\n    durable: Required\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseAndValidate([]byte(base(tc.extra)))
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "agent.audit.durable") {
					t.Fatalf("want a validation error naming agent.audit.durable, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected: %v", err)
			}
		})
	}
}
