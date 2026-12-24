package setup

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/docker-secret-operator/dso/internal/bootstrap"
	"github.com/docker-secret-operator/dso/pkg/api"
)

// State-directory (DSO-DOCTOR-025) and ledger availability
// (DSO-DOCTOR-024) tests. Temporary directories only; an injectable owner stands
// in for root so nothing needs privileges. Root-only behaviour (a real chown to
// root) is covered in internal/bootstrap and skips visibly there.

func stateChecks(t *testing.T, dir string, rootOwned bool) *StateDirChecks {
	t.Helper()
	sc := newStateDirChecks(ModeAgent, dir)
	sc.lookupGID = func() (int, bool) { return os.Getgid(), true }
	if rootOwned {
		sc.statOwnerF = func(fi os.FileInfo) (uint32, uint32, bool) {
			_, gid, ok := statOwner(fi)
			return 0, gid, ok // pretend root owns it; the group is the real one
		}
	}
	return sc
}

func newStateDir(t *testing.T, mode os.FileMode) string {
	t.Helper()
	d, err := os.MkdirTemp("", "dso-state-")
	if err != nil {
		t.Skipf("no temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	if err := os.Chmod(d, 0o700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(d, "lib")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, mode); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestStateDirCheck_025(t *testing.T) {
	t.Run("0770 warns with actual and expected", func(t *testing.T) {
		c := stateChecks(t, newStateDir(t, 0o770), true).checkStateDir()
		assertCheckID(t, c, "DSO-DOCTOR-025")
		assertWarn(t, c)
		for _, want := range []string{"0770", "writable by group or others", "expected root:dso, mode 0750"} {
			if !strings.Contains(c.Detail, want) {
				t.Errorf("detail %q lacks %q", c.Detail, want)
			}
		}
		if !strings.Contains(c.RootCause, "ledger") {
			t.Errorf("root cause must name the ledger consequence: %q", c.RootCause)
		}
		joined := strings.Join(c.Recovery, "\n")
		if !strings.Contains(joined, "bootstrap agent") || !strings.Contains(joined, "never -R") || strings.Contains(joined, "chmod -R") {
			t.Errorf("recovery must name the supported path and never advise recursion: %q", joined)
		}
	})
	t.Run("0750 root passes", func(t *testing.T) {
		assertPass(t, stateChecks(t, newStateDir(t, 0o750), true).checkStateDir())
	})
	t.Run("0700 root passes (stricter)", func(t *testing.T) {
		assertPass(t, stateChecks(t, newStateDir(t, 0o700), true).checkStateDir())
	})
	t.Run("0755 warns (others access)", func(t *testing.T) {
		assertWarn(t, stateChecks(t, newStateDir(t, 0o755), true).checkStateDir())
	})
	t.Run("foreign owner warns", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("SKIPPED (non-root only): the real owner is root here")
		}
		c := stateChecks(t, newStateDir(t, 0o750), false).checkStateDir()
		assertWarn(t, c)
		if !strings.Contains(c.Detail, "expected root") {
			t.Errorf("detail %q", c.Detail)
		}
	})
	t.Run("missing is info", func(t *testing.T) {
		assertInfo(t, stateChecks(t, filepath.Join(os.TempDir(), "dso-state-missing-xyz"), true).checkStateDir())
	})
	t.Run("local mode not applicable", func(t *testing.T) {
		sc := stateChecks(t, newStateDir(t, 0o770), true)
		sc.mode = ModeLocal
		assertInfo(t, sc.checkStateDir())
	})
	t.Run("symlink fails", func(t *testing.T) {
		dir := newStateDir(t, 0o750)
		link := filepath.Join(filepath.Dir(dir), "lnk")
		if err := os.Symlink(dir, link); err != nil {
			t.Fatal(err)
		}
		assertFail(t, stateChecks(t, link, true).checkStateDir())
	})
}

func statSnapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	_ = filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
		if err != nil || p == root {
			return err
		}
		st := fi.Sys().(*syscall.Stat_t)
		out[p] = strings.Join([]string{fi.Mode().String(), string(rune(st.Uid)), string(rune(st.Gid))}, "|")
		return nil
	})
	return out
}

func populateChildren(t *testing.T, dir string) {
	t.Helper()
	for rel, mode := range map[string]os.FileMode{
		"plugins/p": 0o755, "state/rotations.json": 0o600, "vault.db": 0o666, "ledger/ledger.key": 0o400,
	} {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRotationCheck_024_Ledger(t *testing.T) {
	rc := newTestRotationChecks()
	t.Run("active", func(t *testing.T) {
		c := rc.checkLedger(&api.StatusResponse{Ledger: api.LedgerStatusInfo{State: api.LedgerActive}}, nil)
		assertCheckID(t, c, "DSO-DOCTOR-024")
		assertPass(t, c)
	})
	t.Run("disabled warns with code, cause, degraded behaviour and fix", func(t *testing.T) {
		c := rc.checkLedger(&api.StatusResponse{Ledger: api.LedgerStatusInfo{
			State: api.LedgerDisabled, Code: "unsafe_permissions", Message: "/var/lib/dso: writable by group or others",
			Remediation: "chmod 0750 /var/lib/dso", Degraded: "no mass rotation",
		}}, nil)
		assertWarn(t, c)
		if !strings.Contains(c.Detail, "unsafe_permissions") || !strings.Contains(c.RootCause, "no mass rotation") {
			t.Errorf("%+v", c)
		}
		if len(c.Recovery) == 0 || c.Recovery[0] != "chmod 0750 /var/lib/dso" {
			t.Errorf("recovery %v", c.Recovery)
		}
	})
	t.Run("not configured is info", func(t *testing.T) {
		assertInfo(t, rc.checkLedger(&api.StatusResponse{Ledger: api.LedgerStatusInfo{State: api.LedgerNotConfigured}}, nil))
	})
	t.Run("older agent is info", func(t *testing.T) {
		assertInfo(t, rc.checkLedger(&api.StatusResponse{}, nil))
	})
	t.Run("agent unreachable is info", func(t *testing.T) {
		assertInfo(t, rc.checkLedger(nil, os.ErrNotExist))
	})
}

// bootstrapApply is the production primitive under its test-local name.
var bootstrapApply = bootstrap.ApplyDirectoryNoFollow
