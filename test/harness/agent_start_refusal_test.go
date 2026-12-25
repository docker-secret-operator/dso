package harness

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A real agent never creates, repairs or accepts audit state it cannot trust: it exits, names the reason
// and changes no byte of the ledger or the marker.
func TestRealAgents_RefuseUntrustedAuditState(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the dsofault agent; run without -short")
	}
	bin := t.TempDir()
	if err := os.Chmod(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	dso := filepath.Join(bin, "dso-fault")
	goBuild(t, dso, "dsofault")
	read := func(p string) string { b, _ := os.ReadFile(p); return string(b) }
	for name, c := range map[string]struct {
		prepare func(t *testing.T, state string)
		reason  string
	}{
		"uninitialized": {func(*testing.T, string) {}, "not_initialized"},
		"corrupt ledger": {func(t *testing.T, s string) {
			initLedger(t, s)
			p := filepath.Join(s, "audit.jsonl")
			if err := os.WriteFile(p, []byte(strings.Replace(read(p), "activated", "activateX", 1)), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "ledger_invalid"},
		"unsupported schema": {func(t *testing.T, s string) {
			initLedger(t, s)
			p := filepath.Join(s, "audit.state")
			raw := read(p)
			changed := strings.Replace(raw, `"version":2`, `"version":3`, 1)
			if changed == raw {
				t.Fatal("marker layout changed")
			}
			if err := os.WriteFile(p, []byte(changed), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "Durable audit ledger unavailable"},
	} {
		t.Run(name, func(t *testing.T) {
			state, cwd := t.TempDir(), t.TempDir()
			if err := os.Chmod(state, 0o700); err != nil {
				t.Fatal(err)
			}
			c.prepare(t, state)
			if err := os.WriteFile(filepath.Join(cwd, "dso.yaml"), []byte("provider: aws\nconfig:\n  region: us-east-1\nsecrets:\n  - name: s\n    inject: env\n    mappings:\n      A: a\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			ledger, marker := filepath.Join(state, "audit.jsonl"), filepath.Join(state, "audit.state")
			before := read(ledger) + "\x00" + read(marker)
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, dso, "agent", "--config", "dso.yaml", "--socket", filepath.Join(cwd, "a.sock"), "--api-addr", "127.0.0.1:0", "--metrics-addr", "127.0.0.1:0")
			cmd.Dir = cwd
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "DOCKER_HOST=tcp://127.0.0.1:1",
				"DSO_FAULT_STATE_DIR=" + state, "DSO_FAULT_LOCK_DIR=" + t.TempDir(), "DSO_FAULT_LEDGER_DIR=" + t.TempDir()}
			var out bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &out
			if err := cmd.Run(); err == nil || ctx.Err() != nil || !strings.Contains(out.String(), c.reason) {
				t.Fatalf("err=%v ctx=%v want %q in:\n%s", err, ctx.Err(), c.reason, out.String())
			}
			if read(ledger)+"\x00"+read(marker) != before {
				t.Fatal("the audit state was changed")
			}
		})
	}
}
