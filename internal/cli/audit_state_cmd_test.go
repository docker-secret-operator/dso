//go:build unix

package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/docker-secret-operator/dso/internal/audit"
)

// stateCmd runs one audit state command with injected privileges against a synthetic directory only.
func stateCmd(t *testing.T, deps auditStateDeps, args ...string) (string, int) {
	t.Helper()
	for _, a := range args {
		if strings.HasPrefix(a, "/var/") || strings.HasPrefix(a, "--ledger=/var/") {
			t.Fatal("a test must never name a real installation")
		}
	}
	parent := newAuditStateCmds(deps)
	var cmd = parent[0]
	if args[0] == "adopt" {
		cmd = parent[1]
	}
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs(args[1:])
	cmd.SilenceErrors = true
	err := cmd.Execute()
	if err == nil {
		return out.String(), 0
	}
	return out.String(), exitCodeFor(err)
}

func fakeRoot() auditStateDeps {
	d := defaultAuditStateDeps()
	d.euid = func() int { return 0 }
	return d
}

func stateDir(t *testing.T) (string, string) {
	t.Helper()
	d := t.TempDir()
	if err := os.Chmod(d, 0o700); err != nil {
		t.Fatal(err)
	}
	return d, filepath.Join(d, "audit.jsonl")
}

func entries(t *testing.T, d string) int {
	t.Helper()
	e, err := os.ReadDir(d)
	if err != nil {
		t.Fatal(err)
	}
	return len(e)
}

func TestAuditInit_Command(t *testing.T) {
	dir, p := stateDir(t)
	called := false
	user := fakeRoot()
	user.euid = func() int { return 1000 }
	user.init = func(string) error { called = true; return nil }
	if out, code := stateCmd(t, user, "init", "--ledger", p, "--confirm-new-installation", "--json"); code != exitAuditStateRefused || !strings.Contains(out, "not_authorized") || called {
		t.Fatal(out, code, called)
	}
	for name, args := range map[string][]string{
		"confirmation_required": {"init", "--ledger", p},
		"invalid_path":          {"init", "--ledger", "audit.jsonl", "--confirm-new-installation"},
	} {
		if out, code := stateCmd(t, fakeRoot(), args...); code != exitAuditStateRefused || !strings.Contains(out, name) {
			t.Fatal(name, out, code)
		}
	}
	for _, bad := range []string{"", dir + "/../x/audit.jsonl", dir + "/other.jsonl"} {
		if out, _ := stateCmd(t, fakeRoot(), "init", "--ledger", bad, "--confirm-new-installation"); !strings.Contains(out, "invalid_path") {
			t.Fatal(bad, out)
		}
	}
	if entries(t, dir) != 0 {
		t.Fatal("a refused command created something")
	}
	if out, code := stateCmd(t, fakeRoot(), "init", "--ledger", filepath.Join(dir, "missing", "audit.jsonl"), "--confirm-new-installation"); code != exitAuditStateRefused || !strings.Contains(out, "path_missing") || strings.Contains(out, dir) || entries(t, dir) != 0 {
		t.Fatal("missing directory", out, code)
	}
	if out, code := stateCmd(t, fakeRoot(), "init", "--ledger", p, "--confirm-new-installation", "--json"); code != 0 || !strings.Contains(out, `"initialized"`) {
		t.Fatal(out, code)
	}
	before, _ := os.ReadFile(filepath.Join(dir, "audit.state"))
	if out, code := stateCmd(t, fakeRoot(), "init", "--ledger", p, "--confirm-new-installation"); code != exitAuditStateRefused || !strings.Contains(out, "already_initialized") || strings.Contains(out, dir) {
		t.Fatal(out, code)
	}
	if after, _ := os.ReadFile(filepath.Join(dir, "audit.state")); !bytes.Equal(before, after) {
		t.Fatal("the marker changed")
	}
	// existing ledger content and existing evidence are refused and preserved
	for name, file := range map[string]string{"ledger": "audit.jsonl", "evidence": "audit.tail.1.0123456789abcdef.evidence"} {
		d2, p2 := stateDir(t)
		if err := os.WriteFile(filepath.Join(d2, file), []byte("keep\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		out, code := stateCmd(t, fakeRoot(), "init", "--ledger", p2, "--confirm-new-installation")
		b, _ := os.ReadFile(filepath.Join(d2, file))
		if code != exitAuditStateRefused || !strings.Contains(out, "unexpected_existing_state") || string(b) != "keep\n" || entries(t, d2) != 1 {
			t.Fatal(name, out, code)
		}
	}
	if n := len(NewAuditCmd().Commands()); n != 10 {
		t.Fatalf("expected verify, export, init, adopt, incident, ack, status, evidence, activate-v2 and integrity, got %d", n)
	}
}

func TestAuditAdopt_Command(t *testing.T) {
	dir, p := stateDir(t)
	if err := audit.InitializeLedger(p); err != nil {
		t.Fatal(err)
	}
	d, err := audit.OpenDurable(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Append("auth_login", "synthetic", "", "", "", "success"); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "audit.state")); err != nil { // synthetic legacy installation
		t.Fatal(err)
	}
	ledger, _ := os.ReadFile(p)
	recs, err := audit.ReadVerified(p)
	if err != nil {
		t.Fatal(err)
	}
	tip := recs[0].Hash
	full := []string{"adopt", "--ledger", p, "--expect-records", "1", "--expect-tip", tip, "--confirm-legacy-provenance"}

	var got audit.AdoptRequest
	calls := 0
	rec := fakeRoot()
	rec.adopt = func(_ string, r audit.AdoptRequest) error { calls++; got = r; return nil }
	for _, drop := range []string{"--confirm-legacy-provenance", "--expect-records", "--expect-tip"} {
		var args []string
		for i := 0; i < len(full); i++ {
			if full[i] == drop {
				if drop != "--confirm-legacy-provenance" {
					i++
				}
				continue
			}
			args = append(args, full[i])
		}
		if out, code := stateCmd(t, rec, args...); code != exitAuditStateRefused || !strings.Contains(out, "confirmation_required") || calls != 0 {
			t.Fatal(drop, out, code, calls)
		}
	}
	if _, code := stateCmd(t, rec, append(append([]string{}, full...), "--force")...); code == 0 || calls != 0 {
		t.Fatal("there must be no force option")
	}
	if out, code := stateCmd(t, rec, full...); code != 0 || calls != 1 || !got.ConfirmProvenance || got.ExpectedRecords != 1 || got.ExpectedTipHash != tip {
		t.Fatal(out, code, got)
	}
	// the real library still requires real root: an injected command-level identity is not enough
	if os.Geteuid() != 0 {
		if out, code := stateCmd(t, fakeRoot(), full...); code != exitAuditStateRefused || !strings.Contains(out, "not_authorized") {
			t.Fatal(out, code)
		}
	}
	if after, _ := os.ReadFile(p); !bytes.Equal(ledger, after) {
		t.Fatal("the ledger changed")
	}
	if _, err := os.Stat(filepath.Join(dir, "audit.state")); !os.IsNotExist(err) {
		t.Fatal("a marker appeared")
	}
	// a normal start never adopts it
	if _, err := audit.OpenDurable(p); !errors.Is(err, audit.ErrAuditNotInitialized) {
		t.Fatal(err)
	}
}
