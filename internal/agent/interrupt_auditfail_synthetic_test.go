//go:build dsosynthetic

package agent

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/pkg/api"
)

// 3.5: an interruption is protective. It must still resolve, roll back and account for the loss when the audit
// ledger cannot be written, and it must not authorize or deliver any secret.
func TestInterruptAuditFailure_StillProtectsAndAccountsLoss(t *testing.T) {
	secretEnforced(t)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "audit.jsonl")
	if err := audit.InitializeLedger(p); err != nil {
		t.Fatal(err)
	}
	ctl := &audit.SyntheticControl{}
	d, err := audit.OpenSynthetic(p, ctl)
	if err != nil {
		t.Fatal(err)
	}
	audit.SetDurable(d)
	t.Cleanup(func() { audit.SetDurable(nil); _ = d.Close() })
	ctl.FailWrite(errors.New("disk full"))

	s, fd, _ := interruptRig(t, true)
	conn := &agentConn{srv: s, auditUser: "root", tier: tierPrivileged}
	var resp api.InterruptResponse
	if err := conn.InterruptOperation(&api.InterruptRequest{RotationID: n21RID}, &resp); err != nil || !resp.Found || !resp.Resolved {
		t.Fatalf("interruption depended on audit persistence: %v %+v", err, resp)
	}
	rbAssertRolledBack(t, fd, true)
	// no authority was created as a side effect, so nothing can be released or redelivered
	if err := audit.RequireSecret(t.Context(), "files", "allowed"); !errors.Is(err, audit.ErrSecretNotAuthorized) {
		t.Fatal("a secret authorization exists after an audit failure:", err)
	}
	// the lost report is accounted rather than silently dropped
	ctl.FailWrite(nil)
	if st := d.Status(); st.LostEvents == 0 && st.UnknownEvents == 0 {
		t.Fatalf("the unwritable interruption report was not accounted as lost or unknown: %+v", st)
	}
	if st := audit.CurrentRuntimeStats(); !st.IncidentOpen {
		t.Fatalf("no incident was opened for the lost report: %+v", st)
	}
}
