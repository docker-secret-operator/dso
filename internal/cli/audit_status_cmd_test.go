package cli

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/docker-secret-operator/dso/internal/audit"
)

func TestAuditStatusAndEvidence_AreReadOnly(t *testing.T) {
	dir, p := stateDir(t)
	run := func(args ...string) string {
		cmd := NewAuditCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			t.Fatal(args, err)
		}
		return out.String()
	}
	if s := run("status", "--file", p); !strings.Contains(s, "Initialized: no") || entries(t, dir) != 0 {
		t.Fatal(s)
	}
	if err := audit.InitializeLedger(p); err != nil {
		t.Fatal(err)
	}
	n := entries(t, dir)
	s := run("status", "--file", p)
	if !strings.Contains(s, "Initialized: yes (fresh)") || !strings.Contains(s, "Schema: v1") || !strings.Contains(s, "Open incident: false") {
		t.Fatal(s)
	}
	if s := run("evidence", "--file", filepath.Join(dir, "audit.jsonl")); !strings.Contains(s, "Evidence files: 0 of 32") || entries(t, dir) != n {
		t.Fatal(s)
	}
}
