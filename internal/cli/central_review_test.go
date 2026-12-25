package cli

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/docker-secret-operator/dso/internal/store/sqlite"
)

// mismatchedRestoreFixture is restoreFixture with an active database whose structure does not match the
// DSO schema, so restore demands its second confirmation.
func mismatchedRestoreFixture(t *testing.T) (*centralEnv, string) {
	t.Helper()
	e, cand := restoreFixture(t)
	db, err := sql.Open("sqlite", e.db)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`CREATE TABLE extra(a)`); err != nil {
		t.Fatal(err)
	}
	return e, cand
}

func TestCentralRestoreCmd_SecondConfirmation(t *testing.T) {
	for name, tc := range map[string]struct {
		stdin string
		force bool
		ok    bool
	}{
		"both prompts answered":            {"y\ny\n", false, true},
		"force still asks the second":      {"y\n", true, true},
		"force does not answer the second": {"", true, false},
		"second prompt declined":           {"y\nn\n", false, false},
	} {
		t.Run(name, func(t *testing.T) {
			e, cand := mismatchedRestoreFixture(t)
			before, err := os.ReadFile(e.db)
			if err != nil {
				t.Fatal(err)
			}
			args := []string{"restore", "--from", cand}
			if tc.force {
				args = append(args, "--force")
			}
			stdout, _, err := e.run(t, tc.stdin, append(args, e.file()...)...)
			preserved, _ := filepath.Glob(e.db + ".pre-restore-raw-*")
			if len(preserved) != 1 {
				t.Fatalf("raw preservations: %v (%v)", preserved, err)
			}
			if !tc.ok {
				after, _ := os.ReadFile(e.db)
				if err == nil || string(before) != string(after) {
					t.Fatalf("an unconfirmed restore must fail and change nothing: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err, stdout)
			}
			displaced, _ := filepath.Glob(e.db + ".replaced-*")
			if len(displaced) != 1 || !strings.Contains(stdout, "Raw preservation: "+preserved[0]) ||
				!strings.Contains(stdout, "Original files moved to: "+displaced[0]) {
				t.Fatalf("recovery copies not reported (%v): %q", displaced, stdout)
			}
			if strings.Contains(stdout, "Safety snapshot:") {
				t.Fatalf("this flow takes no safety snapshot: %q", stdout)
			}
		})
	}
}

func TestCentralBackupCmd_DirectorySyncWarningIsNotAFailure(t *testing.T) {
	e, _ := restoreFixture(t)
	orig := centralBackup
	t.Cleanup(func() { centralBackup = orig })
	centralBackup = warnDirectorySync(orig, errors.New("injected directory sync failure"))
	out := filepath.Join(e.dir, "warned.db")
	stdout, stderr, err := e.run(t, "", append([]string{"backup", "--out", out}, e.file()...)...)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout, "Backup written to "+out) || !strings.Contains(stderr, "injected directory sync failure") {
		t.Fatalf("stdout %q stderr %q", stdout, stderr)
	}
}

func warnDirectorySync(backup centralBackupFunc, cause error) centralBackupFunc {
	return func(ctx context.Context, st *sqlite.Store, out string) (string, error) {
		path, err := backup(ctx, st, out)
		if err != nil {
			return path, err
		}
		return path, sqlite.NewBackupDirectorySyncErrorForTesting(cause)
	}
}
