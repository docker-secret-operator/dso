package harness

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

var releaseCLI struct {
	sync.Once
	dir, path string
}

// initLedger creates the disposable audit state of one test agent with the supported production commands of
// a release build (no tags): initialization with schema v2. Those commands are root-only, so an
// unprivileged run executes them as root of a private user namespace, which owns nothing outside the test
// directories. It fails, never skips, when that is impossible on Linux.
func initLedger(t *testing.T, stateDir string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("UNVERIFIED: ledger initialization for real agents needs a Linux user namespace")
	}
	if strings.HasPrefix(stateDir, "/var/lib/dso") {
		t.Fatalf("refusing to initialize %s", stateDir)
	}
	releaseCLI.Do(func() {
		d, err := os.MkdirTemp("", "dsocli")
		if err != nil {
			t.Fatal(err)
		}
		releaseCLI.dir, releaseCLI.path = d, filepath.Join(d, "dso")
		goBuildPkg(t, releaseCLI.path, "./cmd/dso")
	})
	args := []string{releaseCLI.path, "audit", "init", "--ledger", filepath.Join(stateDir, "audit.jsonl"),
		"--confirm-new-installation", "--schema-v2"}
	if os.Geteuid() != 0 {
		args = append([]string{"unshare", "--user", "--map-root-user"}, args...)
	}
	c := exec.Command(args[0], args[1:]...)
	c.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir()}
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("initializing the test ledger: %v\n%s", err, out)
	}
}
