//go:build unix

package cli

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/internal/auditgate"
)

// The latch is process-wide and permanent, so its test runs in a fresh process of this test binary.
func TestAgentBarrier_RequiredFromTheStartOfAgentAudit(t *testing.T) {
	if dir := os.Getenv("DSO_TEST_BARRIER_DIR"); dir != "" {
		before := audit.Admit(audit.AdmitSecretRelease)
		_, _, err := startAgentAudit(zap.NewNop(), filepath.Join(dir, "audit.jsonl")) // refused: not initialized
		after := audit.Admit(audit.AdmitSecretRelease)
		if before != nil || err == nil || !errors.Is(after, audit.ErrNotAdmitted) {
			_, _ = os.Stdout.WriteString("BARRIER-MISSING\n")
			os.Exit(3)
		}
		_, _ = os.Stdout.WriteString("BARRIER-OK\n")
		os.Exit(0)
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestAgentBarrier_RequiredFromTheStartOfAgentAudit$")
	cmd.Env = append(os.Environ(), "DSO_TEST_BARRIER_DIR="+dir)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "BARRIER-OK") {
		t.Fatalf("a process that failed to establish durable audit still admits Critical operations: %v\n%s", err, out)
	}
}

func TestAgentBarrier_ShutdownSealsAdmissionBeforeCancelling(t *testing.T) {
	_, p := foundationState(t)
	_, teardown, err := startAuditFoundation(zap.NewNop(), auditgate.Config{LedgerPath: p})
	if err != nil {
		t.Fatal(err)
	}
	defer teardown()
	if err := audit.Admit(audit.AdmitRotation); err != nil {
		t.Fatal(err)
	}
	cancelled := false
	beginAgentShutdown(func() {
		cancelled = true
		if err := audit.Admit(audit.AdmitRotation); !errors.Is(err, audit.ErrNotAdmitted) {
			t.Errorf("work is cancelled while Critical operations are still admitted: %v", err)
		}
	})
	if !cancelled || audit.Admit(audit.AdmitSecretRelease) == nil || audit.CurrentDurableStatus().CriticalEligible {
		t.Fatal("admission is open after shutdown began")
	}
}

// The agent command itself is not executed; this pins that it uses the two entry points, in order.
func TestAgentBarrier_TheCommandUsesBothEntryPoints(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "agent.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var calls []string
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Name.Name != "NewAgentCmd" {
			continue
		}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok {
				if id, ok := c.Fun.(*ast.Ident); ok {
					switch id.Name {
					case "startAgentAudit", "startDurableAudit", "establishAgentRuntimeDir", "beginAgentShutdown", "closeAudit", "restShutdown", "stop":
						calls = append(calls, id.Name)
					}
				}
			}
			return true
		})
	}
	got := strings.Join(calls, " ")
	if got != "stop startAgentAudit establishAgentRuntimeDir beginAgentShutdown restShutdown closeAudit" {
		t.Fatalf("agent audit ordering changed: %s", got)
	}
}
