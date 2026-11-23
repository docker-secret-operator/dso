package harness

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/docker-secret-operator/dso/internal/audit"
)

// TestRealAgents_SecondAgentOnTheSameStateDirRefusesBeforeAnySideEffect runs two COMPLETE dsofault agent
// processes. Everything lives under private temporary directories (the audit ledger follows
// DSO_FAULT_STATE_DIR); nothing here may touch /var/lib/dso.
//
// Agent B shares A's state directory (so the audit ledger) but has its own lock directory, applied-version
// ledger directory, home directory and socket paths. Because audit ownership is acquired before any other
// startup work, B must exit with the ownership error and leave those directories and sockets untouched.
func TestRealAgents_SecondAgentOnTheSameStateDirRefusesBeforeAnySideEffect(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the dsofault agent; run without -short")
	}
	bin := t.TempDir()
	if err := os.Chmod(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	dso := filepath.Join(bin, "dso-fault")
	goBuild(t, dso, "dsofault")

	priv := func(name string) string {
		d := filepath.Join(bin, name)
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
		return d
	}
	state, lockA, ledA, homeA, cwdA := priv("state"), priv("lockA"), priv("ledgerA"), priv("homeA"), priv("cwdA")
	lockB, ledB, homeB, cwdB := priv("lockB"), priv("ledgerB"), priv("homeB"), priv("cwdB")
	for _, d := range []string{state, lockA, ledA, lockB, ledB} {
		if strings.HasPrefix(d, "/var/lib/dso") {
			t.Fatalf("refusing to use %s", d)
		}
	}
	socks, err := os.MkdirTemp("", "dsoo") // short path: unix sockets are limited to ~108 bytes
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(socks) })

	pw := "correct horse battery staple"
	hash, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	cfg := fmt.Sprintf(`provider: aws
config:
  region: us-east-1
agent:
  cache: true
  watch:
    mode: polling
    polling_interval: 5m
secrets:
  - name: my-database-secret
    inject: env
    rotation: true
    mappings:
      DB_PASSWORD: password
webui:
    enabled: true
    username: operator
    password_hash: %q
`, string(hash))
	for _, d := range []string{cwdA, cwdB} {
		if err := os.WriteFile(filepath.Join(d, "dso.yaml"), []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	freePort := func() int {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		return l.Addr().(*net.TCPAddr).Port
	}
	mk := func(cwd, home, lock, led, sock, drv string, api, met int) *exec.Cmd {
		c := exec.Command(dso, "agent", "--config", "dso.yaml", "--socket", sock, "--driver-socket", drv,
			"--api-addr", fmt.Sprintf("127.0.0.1:%d", api), "--metrics-addr", fmt.Sprintf("127.0.0.1:%d", met))
		c.Dir = cwd
		c.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "DOCKER_HOST=tcp://127.0.0.1:1",
			"DSO_FAULT_STATE_DIR=" + state, "DSO_FAULT_LOCK_DIR=" + lock, "DSO_FAULT_LEDGER_DIR=" + led}
		return c
	}
	apiA, apiB := freePort(), freePort()
	sockA, drvA := filepath.Join(socks, "a.sock"), filepath.Join(socks, "adrv.sock")
	sockB, drvB := filepath.Join(socks, "b.sock"), filepath.Join(socks, "bdrv.sock")

	var outA bytes.Buffer
	a := mk(cwdA, homeA, lockA, ledA, sockA, drvA, apiA, freePort())
	a.Stdout, a.Stderr = &outA, &outA
	if err := a.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Process.Kill(); _ = a.Wait() })
	healthy := func(port int) bool {
		c := http.Client{Timeout: 2 * time.Second}
		r, err := c.Get(fmt.Sprintf("http://127.0.0.1:%d/health", port))
		if err != nil {
			return false
		}
		_ = r.Body.Close()
		return r.StatusCode == 200
	}
	for i := 0; i < 80 && !healthy(apiA); i++ {
		time.Sleep(250 * time.Millisecond)
	}
	if !healthy(apiA) {
		t.Fatalf("agent A did not become healthy:\n%s", outA.String())
	}
	// acknowledged audit records through real logins
	for i := 0; i < 3; i++ {
		resp, err := http.Post(fmt.Sprintf("http://127.0.0.1:%d/api/auth/login", apiA), "application/json",
			strings.NewReader(fmt.Sprintf(`{"username":"operator","password":%q}`, pw)))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	ledger := filepath.Join(state, "audit.jsonl")
	var before []byte
	for i := 0; i < 40; i++ {
		before, _ = os.ReadFile(ledger)
		if bytes.Count(before, []byte("\n")) >= 3 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if bytes.Count(before, []byte("\n")) < 3 {
		t.Fatalf("A has not acknowledged any audit records: %q", before)
	}
	sa, _ := os.Stat(sockA)

	// ---- B: same state directory, everything else distinct ------------------------------------
	var outB bytes.Buffer
	b := mk(cwdB, homeB, lockB, ledB, sockB, drvB, apiB, freePort())
	b.Stdout, b.Stderr = &outB, &outB
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	done := make(chan error, 1)
	if err := b.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { done <- b.Wait() }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatalf("agent B exited 0 although another agent owns the audit ledger:\n%s", outB.String())
		}
		if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() == 0 {
			t.Fatalf("B: %v", err)
		}
	case <-ctx.Done():
		_ = b.Process.Kill()
		t.Fatalf("agent B kept running:\n%s", outB.String())
	}
	if !strings.Contains(outB.String(), "owned by another process") {
		t.Fatalf("B must name the ownership conflict:\n%s", outB.String())
	}
	// no side effect before the refusal
	for name, d := range map[string]string{"lock dir": lockB, "applied-version ledger dir": ledB, "home": homeB} {
		if ents, _ := os.ReadDir(d); len(ents) != 0 {
			t.Errorf("B created state in its %s before refusing: %v", name, ents)
		}
	}
	for _, p := range []string{sockB, drvB} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("B created socket %s before refusing", p)
		}
	}
	if healthy(apiB) {
		t.Error("B is serving")
	}
	for _, bad := range []string{"Starting local Unix socket", "Starting Docker Secret Driver", "Applied-version ledger"} {
		if strings.Contains(outB.String(), bad) {
			t.Errorf("B logged %q: startup work happened before ownership was checked", bad)
		}
	}
	// A is unaffected and its acknowledged bytes are intact
	if !healthy(apiA) {
		t.Error("A stopped being healthy")
	}
	if sb, err := os.Stat(sockA); err != nil || !os.SameFile(sa, sb) {
		t.Error("A's IPC socket was replaced")
	}
	after, _ := os.ReadFile(ledger)
	if !bytes.HasPrefix(after, before) {
		t.Fatal("an acknowledged ledger byte changed")
	}
	if _, err := audit.ReadVerified(ledger); err != nil {
		t.Fatalf("ledger no longer verifies: %v", err)
	}
}
