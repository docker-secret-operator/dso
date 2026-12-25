package harness

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/docker-secret-operator/dso/internal/audit/evidence/s3test"
)

// TestRealIntegrity_ActivateOperateViolateAndRestart drives the real binary and
// agent against a synthetic S3 endpoint: explicit activation, protected
// operations under enforcement, independent verification, outage, tampering,
// refusal that survives a restart. It qualifies no real object store.
func TestRealIntegrity_ActivateOperateViolateAndRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the dsofault agent; run without -short")
	}
	if os.Geteuid() != 0 {
		t.Skip("activation needs root; mandatory qualification runs this as namespace root")
	}
	base := t.TempDir()
	if err := os.Chmod(base, 0o700); err != nil {
		t.Fatal(err)
	}
	dso := filepath.Join(base, "dso-fault")
	goBuild(t, dso, "dsofault")
	if err := os.Chmod(dso, 0o700); err != nil {
		t.Fatal(err)
	}
	root := shortRoot(t)
	initLedger(t, root.State)
	srv := s3test.New()
	defer srv.Close()
	write := func(name, body string) string {
		p := filepath.Join(base, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cred := write("cred.json", `{"access_key_id":"SYNTHETIC","secret_access_key":"synthetic"}`)
	env, err := SanitizedEnv(os.Environ(), "tcp://127.0.0.1:1", map[string]string{"HOME": root.Home,
		"DSO_FAULT_STATE_DIR": root.State, "DSO_FAULT_LOCK_DIR": root.Lock, "DSO_FAULT_LEDGER_DIR": root.Ledger})
	if err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, int) {
		t.Helper()
		c := exec.Command(dso, args...) // #nosec G204 -- the binary built above
		c.Env, c.Dir = env, base
		out, err := c.CombinedOutput()
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return string(out), ee.ExitCode()
		}
		if err != nil {
			t.Fatal(err)
		}
		return string(out), 0
	}
	must := func(args ...string) string {
		t.Helper()
		out, code := run(args...)
		if code != 0 {
			t.Fatalf("%v: exit %d\n%s", args, code, out)
		}
		return out
	}
	field := func(out, label string) string {
		t.Helper()
		for _, l := range strings.Split(out, "\n") {
			if v, ok := strings.CutPrefix(l, label+": "); ok {
				return v
			}
		}
		t.Fatalf("no %q in:\n%s", label, out)
		return ""
	}
	central := []string{"--db", filepath.Join(base, "central", "c.db"), "--key-provider", "file", "--key-file", filepath.Join(base, "keys", "root.key")}
	cmd := func(a ...string) []string { return append(a, central...) }
	backend := []string{"--endpoint", srv.URL, "--region", "us-east-1", "--bucket", "evidence", "--path-style", "--credentials-file", cred}

	// Not activated: ordinary behaviour.
	must(cmd("central", "init")...)

	pub := field(must("audit", "integrity", "keygen"), "public key")
	activate := append([]string{"audit", "integrity", "activate", "--public-key", pub, "--max-age-seconds", "3600", "--max-unanchored-records", "1000"}, backend...)
	if out, code := run(activate...); code == 0 {
		t.Fatalf("activated without the independence declaration:\n%s", out)
	}
	activate = append(activate, "--declare-independent-store")
	srv.Set(func(s *s3test.Server) { s.NoLock = true })
	if out, code := run(activate...); code == 0 || !strings.Contains(out, "Object Lock") {
		t.Fatalf("activated without retention: %d\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(root.State, "integrity", "state.json")); !os.IsNotExist(err) {
		t.Fatal("a refused activation left state behind")
	}
	// Interrupted: prerequisites pass, then the first checkpoint cannot be stored.
	srv.Set(func(s *s3test.Server) { s.NoLock, s.RejectCheckpoints = false, true })
	out, code := run(activate...)
	if code == 0 || !strings.Contains(out, "activation is incomplete") {
		t.Fatalf("interrupted activation: %d\n%s", code, out)
	}
	ledgerID := field(out, "ledger id")
	marker, err := os.ReadFile(filepath.Join(root.State, "audit.state"))
	if err != nil || !strings.Contains(string(marker), `"format":3`) {
		t.Fatalf("marker: %s %v", marker, err)
	}
	if out, code := run(cmd("central", "project", "create", "half-activated")...); code == 0 {
		t.Fatalf("operated during an incomplete activation:\n%s", out)
	}
	// Resumption keeps the recorded identities.
	srv.Set(func(s *s3test.Server) { s.RejectCheckpoints = false })
	if again := must(activate...); field(again, "ledger id") != ledgerID {
		t.Fatalf("identities changed on resume:\n%s", again)
	}
	if out, code := run(activate...); code == 0 {
		t.Fatalf("activated twice:\n%s", out)
	}

	// Enforced and healthy: a protected mutation works and is anchored.
	before := len(srv.Keys())
	must(cmd("central", "project", "create", "alpha")...)
	if len(srv.Keys()) <= before {
		t.Fatal("no checkpoint was published for the operation")
	}
	trusted := filepath.Join(base, "verifier", "trusted.json")
	verify := append([]string{"audit", "integrity", "verify", "--ledger-id", ledgerID, "--public-key", pub, "--max-age", "1h",
		"--trusted-state", trusted, "--json", "--ledger-copy", filepath.Join(root.State, "audit.jsonl")}, backend...)
	if out, code := run(verify...); code == 0 {
		t.Fatalf("verified with no trusted state and no --accept-first:\n%s", out)
	}
	report := must(append(verify, "--accept-first")...)
	var r struct {
		Verdict       string `json:"verdict"`
		LedgerChecked bool   `json:"ledger_checked"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(report)), &r); err != nil || r.Verdict != "ok" || !r.LedgerChecked {
		t.Fatalf("%v\n%s", err, report)
	}

	// The real agent attaches, reports current evidence and stops cleanly.
	if err := root.WriteConfig(AgentConfig{OwnerID: "dso-crash-0123abcd", VaultAddr: "http://127.0.0.1:1", VaultToken: "t",
		Secrets: []SecretSpec{{Name: "s", Mode: "env", Strategy: Rolling, Mapping: map[string]string{"k": "K"}}}}); err != nil {
		t.Fatal(err)
	}
	agentEnv := append(append([]string{}, env...), "DSO_AUTH_TOKEN=at-0123456789abcdef0123456789abcdef")
	startAgent := func(n int) *Proc {
		p, err := Start(Spec{Path: dso, Args: root.AgentArgs("127.0.0.1:0", "127.0.0.1:0"), Dir: root.Cfg, Env: agentEnv, LogPath: root.AgentLog(n)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = p.TerminateGroup(5 * time.Second) })
		return p
	}
	waitLog := func(n int, s string) {
		t.Helper()
		for i := 0; i < 300; i++ {
			if b, _ := os.ReadFile(root.AgentLog(n)); strings.Contains(string(b), s) {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("agent log never said %q:\n%s", s, readTail(root.AgentLog(n)))
	}
	stop := func(p *Proc, n int) {
		t.Helper()
		if err := p.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		info, err := p.WaitExit(60 * time.Second)
		if err != nil || !info.Exited || info.Code != 0 {
			t.Fatalf("agent stop: %v %v\n%s", info, err, readTail(root.AgentLog(n)))
		}
		_ = p.KillStragglers()
	}
	p := startAgent(1)
	waitLog(1, "external evidence is current")
	waitLog(1, "DSO Agent is now running")
	stop(p, 1)

	// Strict policy: an unreachable store refuses, recovery of the store restores.
	srv.Set(func(s *s3test.Server) { s.Down = true })
	if out, code := run(cmd("central", "project", "create", "during-outage")...); code == 0 {
		t.Fatalf("strict mode allowed an unverified operation:\n%s", out)
	}
	srv.Set(func(s *s3test.Server) { s.Down = false })
	must(cmd("central", "project", "create", "after-outage")...)
	must(verify...)

	// Tampering with the evidence is a sticky violation.
	var latest string
	for _, k := range srv.Keys() {
		if strings.HasSuffix(k, ".ckpt") {
			latest = k
		}
	}
	srv.Overwrite(latest, []byte("forged"))
	if out, code := run(cmd("central", "project", "create", "tampered")...); code == 0 {
		t.Fatalf("operated on conflicting evidence:\n%s", out)
	}
	if out, code := run(verify...); code != 22 {
		t.Fatalf("verifier: exit %d, want 22 (conflict)\n%s", code, out)
	}
	if status := must("audit", "integrity", "status"); !strings.Contains(status, `"violation"`) {
		t.Fatalf("status:\n%s", status)
	}
	p = startAgent(2) // the agent still serves status and recovery, restricted
	waitLog(2, "Audit integrity is not healthy")
	waitLog(2, "integrity_violation")
	stop(p, 2)
	if out, code := run(cmd("central", "project", "create", "after-restart")...); code == 0 {
		t.Fatalf("a restart cleared the violation:\n%s", out)
	}

	// Removing the local state does not switch enforcement off.
	if err := os.RemoveAll(filepath.Join(root.State, "integrity", "state.json")); err != nil {
		t.Fatal(err)
	}
	if out, code := run(cmd("central", "project", "create", "no-state")...); code == 0 {
		t.Fatalf("deleting the state disabled enforcement:\n%s", out)
	}
}
