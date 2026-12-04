package uiconfig

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func tmpCfg(t *testing.T, content string, mode os.FileMode) (string, string) {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "dso.yaml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return dir, p
}

func entries(t *testing.T, dir string) []string {
	t.Helper()
	es, _ := os.ReadDir(dir)
	var n []string
	for _, e := range es {
		n = append(n, e.Name())
	}
	return n
}

func statID(t *testing.T, p string) fileID {
	t.Helper()
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := idOf(fi)
	return id
}

// otherGroup returns a supplementary group of the test user different from the file's gid.
func otherGroup(t *testing.T, gid int) int {
	t.Helper()
	gs, _ := os.Getgroups()
	for _, g := range gs {
		if g != gid {
			return g
		}
	}
	return -1
}

func TestWriteConfig_ReplacesAtomically_BackupMode0600_NoLeftovers(t *testing.T) {
	dir, p := tmpCfg(t, "old: 1\n", 0o640)
	w, err := WriteConfig(p, []byte("old: 1\n"), []byte("new: 2\n"), FileOps{})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(p)
	if string(got) != "new: 2\n" {
		t.Fatalf("content %q", got)
	}
	b, err := os.ReadFile(w.BackupPath)
	if err != nil || string(b) != "old: 1\n" {
		t.Fatalf("backup %q %v", b, err)
	}
	if fi, _ := os.Stat(w.BackupPath); fi.Mode().Perm() != 0o600 {
		t.Fatalf("backup mode %v", fi.Mode().Perm())
	}
	if !strings.Contains(filepath.Base(w.BackupPath), "dso.yaml.bak-") {
		t.Fatalf("backup name %s", w.BackupPath)
	}
	if n := entries(t, dir); len(n) != 2 {
		t.Fatalf("expected the file and one backup only, got %v", n)
	}
}

func TestWriteConfig_PreservesPermissionBits(t *testing.T) {
	for _, mode := range []os.FileMode{0o640, 0o600, 0o644, 0o660} {
		_, p := tmpCfg(t, "a: 1\n", mode)
		before := statID(t, p)
		if _, err := WriteConfig(p, []byte("a: 1\n"), []byte("a: 2\n"), FileOps{}); err != nil {
			t.Fatal(err)
		}
		if after := statID(t, p); after != before || after.mode != mode {
			t.Fatalf("%04o: before %+v after %+v", mode, before, after)
		}
	}
}

func TestWriteConfig_PreservesOwnerAndGroup_UsingRealChown(t *testing.T) {
	_, p := tmpCfg(t, "a: 1\n", 0o640)
	g := otherGroup(t, statID(t, p).gid)
	if g < 0 {
		t.Skip("the test user has no second group to prove group preservation with")
	}
	if err := os.Chown(p, -1, g); err != nil {
		t.Skipf("cannot chgrp: %v", err)
	}
	before := statID(t, p)
	if _, err := WriteConfig(p, []byte("a: 1\n"), []byte("a: 2\n"), FileOps{}); err != nil {
		t.Fatal(err)
	}
	if after := statID(t, p); after != before || after.gid != g {
		t.Fatalf("group not preserved: before %+v after %+v", before, after)
	}
}

func TestWriteConfig_ChownIsOnlyAttemptedWhenNeeded_AndFailureAborts(t *testing.T) {
	_, p := tmpCfg(t, "a: 1\n", 0o640)
	calls := 0
	ops := DefaultFileOps()
	ops.FChown = func(*os.File, int, int) error { calls++; return nil }
	if _, err := WriteConfig(p, []byte("a: 1\n"), []byte("a: 2\n"), ops); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("chown must not be attempted when the new file already has the owner (%d calls)", calls)
	}

	// Different group => chown is required; if it fails the update must NOT be applied.
	_, p2 := tmpCfg(t, "a: 1\n", 0o640)
	g := otherGroup(t, statID(t, p2).gid)
	if g < 0 {
		t.Skip("no second group")
	}
	if err := os.Chown(p2, -1, g); err != nil {
		t.Skip("cannot chgrp")
	}
	ops.FChown = func(*os.File, int, int) error { return syscall.EPERM }
	_, err := WriteConfig(p2, []byte("a: 1\n"), []byte("a: 2\n"), ops)
	if err == nil || !strings.Contains(err.Error(), "original owner and group") {
		t.Fatalf("err = %v", err)
	}
	if b, _ := os.ReadFile(p2); string(b) != "a: 1\n" {
		t.Fatal("the original must be untouched when ownership cannot be preserved")
	}
	for _, n := range entries(t, filepath.Dir(p2)) {
		if strings.Contains(n, ".tmp-") {
			t.Fatalf("temporary file left behind: %s", n)
		}
	}
}

func TestWriteConfig_RenameFailure_LeavesOriginalAndCleansTemp(t *testing.T) {
	dir, p := tmpCfg(t, "a: 1\n", 0o640)
	ops := DefaultFileOps()
	ops.Rename = func(string, string) error { return errors.New("disk on fire") }
	w, err := WriteConfig(p, []byte("a: 1\n"), []byte("a: 2\n"), ops)
	if err == nil || !strings.Contains(err.Error(), "disk on fire") {
		t.Fatalf("%v", err)
	}
	if b, _ := os.ReadFile(p); string(b) != "a: 1\n" {
		t.Fatal("original changed")
	}
	if _, serr := os.Stat(w.BackupPath); serr != nil {
		t.Fatal("the backup must remain")
	}
	for _, n := range entries(t, dir) {
		if strings.Contains(n, ".tmp-") {
			t.Fatalf("temp left: %s", n)
		}
	}
}

func TestWriteConfig_ConcurrentModification_IsDetectedAndPreserved(t *testing.T) {
	dir, p := tmpCfg(t, "a: 1\n", 0o640)
	ops := DefaultFileOps()
	ops.BeforeRename = func(path string) {
		_ = os.WriteFile(path, []byte("a: 1\nconcurrent: edit\n"), 0o640) // someone else edits meanwhile
	}
	_, err := WriteConfig(p, []byte("a: 1\n"), []byte("a: 2\n"), ops)
	if !errors.Is(err, ErrConcurrentModification) {
		t.Fatalf("err = %v", err)
	}
	if b, _ := os.ReadFile(p); string(b) != "a: 1\nconcurrent: edit\n" {
		t.Fatalf("the concurrent edit must survive, got %q", b)
	}
	for _, n := range entries(t, dir) {
		if strings.Contains(n, ".tmp-") {
			t.Fatalf("temp left: %s", n)
		}
	}
}

func TestWriteConfig_FileChangedSincePlanning_IsRefused(t *testing.T) {
	_, p := tmpCfg(t, "a: 1\nextra: true\n", 0o640)
	_, err := WriteConfig(p, []byte("a: 1\n"), []byte("a: 2\n"), FileOps{})
	if !errors.Is(err, ErrConcurrentModification) {
		t.Fatalf("err = %v", err)
	}
	if b, _ := os.ReadFile(p); string(b) != "a: 1\nextra: true\n" {
		t.Fatal("file modified")
	}
}

func TestWriteConfig_RefusesSymlinkAndNonRegular(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.yaml")
	_ = os.WriteFile(real, []byte("a: 1\n"), 0o600)
	link := filepath.Join(dir, "dso.yaml")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteConfig(link, []byte("a: 1\n"), []byte("a: 2\n"), FileOps{}); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("symlink: %v", err)
	}
	if b, _ := os.ReadFile(real); string(b) != "a: 1\n" {
		t.Fatal("symlink target modified")
	}
	if _, err := WriteConfig(dir, nil, nil, FileOps{}); err == nil {
		t.Fatal("a directory must be refused")
	}
	if _, err := ReadConfig(link); err == nil {
		t.Fatal("ReadConfig must not follow a symlink")
	}
}

func TestWriteConfig_BackupsAreNeverOverwrittenOrRemoved(t *testing.T) {
	dir, p := tmpCfg(t, "v: 1\n", 0o640)
	ops := DefaultFileOps()
	ops.Now = func() time.Time { return time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC) } // same second every time
	content := "v: 1\n"
	var backups []string
	for i := 2; i <= 4; i++ {
		next := strings.Replace(content, content[3:4], string(rune('0'+i)), 1)
		w, err := WriteConfig(p, []byte(content), []byte(next), ops)
		if err != nil {
			t.Fatal(err)
		}
		backups = append(backups, w.BackupPath)
		content = next
	}
	seen := map[string]bool{}
	for i, b := range backups {
		if seen[b] {
			t.Fatalf("backup name reused: %s", b)
		}
		seen[b] = true
		data, err := os.ReadFile(b)
		if err != nil || string(data) != "v: "+string(rune('0'+i+1))+"\n" {
			t.Fatalf("backup %d = %q %v", i, data, err)
		}
	}
	if len(entries(t, dir)) != 4 { // the file + 3 backups
		t.Fatalf("%v", entries(t, dir))
	}
}

func TestWriteConfig_VerifyFailureRestoresTheOriginal(t *testing.T) {
	_, p := tmpCfg(t, "a: 1\n", 0o640)
	ops := DefaultFileOps()
	n := 0
	ops.Rename = func(o, nw string) error {
		n++
		if err := os.Rename(o, nw); err != nil {
			return err
		}
		if n == 1 { // corrupt only the first replacement
			return os.WriteFile(nw, []byte("garbage"), 0o640)
		}
		return nil
	}
	w, err := WriteConfig(p, []byte("a: 1\n"), []byte("a: 2\n"), ops)
	if !errors.Is(err, ErrVerifyFailed) || !strings.Contains(err.Error(), "original was restored") {
		t.Fatalf("err = %v", err)
	}
	if b, _ := os.ReadFile(p); string(b) != "a: 1\n" {
		t.Fatalf("original not restored: %q", b)
	}
	if _, serr := os.Stat(w.BackupPath); serr != nil {
		t.Fatal("backup missing")
	}
}

func TestWriteConfig_SyncsTheDirectoryAfterRename(t *testing.T) {
	dir, p := tmpCfg(t, "a: 1\n", 0o640)
	ops := DefaultFileOps()
	var synced []string
	renamed := false
	inner := ops.Rename
	ops.Rename = func(o, n string) error { renamed = true; return inner(o, n) }
	ops.SyncDir = func(d string) error {
		if !renamed {
			t.Fatal("the directory was synced before the rename")
		}
		synced = append(synced, d)
		return nil
	}
	if _, err := WriteConfig(p, []byte("a: 1\n"), []byte("a: 2\n"), ops); err != nil {
		t.Fatal(err)
	}
	if len(synced) != 1 || synced[0] != dir {
		t.Fatalf("synced %v", synced)
	}
}

func TestReadConfig_IsBounded(t *testing.T) {
	_, p := tmpCfg(t, "", 0o600)
	if err := os.WriteFile(p, bytes.Repeat([]byte("x"), maxConfigBytes+10), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadConfig(p); err == nil {
		t.Fatal("an oversized file must be refused")
	}
}

// ---- M2: the state after WriteConfig is explicit, never inferred from an error string ----

// Regression for the reported defect: the rename succeeded, then the directory fsync failed.
func TestWriteConfig_DirSyncFailureAfterRename_ReportsReplacedNotUnchanged(t *testing.T) {
	dir, p := tmpCfg(t, "a: 1\n", 0o640)
	ops := DefaultFileOps()
	ops.SyncDir = func(string) error { return errors.New("EIO: simulated directory fsync failure") }
	w, err := WriteConfig(p, []byte("a: 1\n"), []byte("a: 2\n"), ops)

	var de *DurabilityError
	if !errors.As(err, &de) {
		t.Fatalf("err = %v, want a *DurabilityError", err)
	}
	if w.State != StateReplaced {
		t.Fatalf("State = %v, want replaced: the file HAS changed", w.State)
	}
	if b, _ := os.ReadFile(p); string(b) != "a: 2\n" {
		t.Fatalf("on disk %q: the new content must be in place", b)
	}
	if bk, err := os.ReadFile(w.BackupPath); err != nil || string(bk) != "a: 1\n" {
		t.Fatalf("the backup must hold the original: %q %v", bk, err)
	}
	if strings.Contains(err.Error(), "not updated") || strings.Contains(err.Error(), "unchanged") || !strings.Contains(err.Error(), "durab") {
		t.Fatalf("the message must report in-place-but-not-confirmed-durable, got %q", err)
	}
	if errors.Is(err, ErrVerifyFailed) || errors.Is(err, ErrConcurrentModification) {
		t.Fatal("a sync failure is not a verification or concurrency failure")
	}
	for _, n := range entries(t, dir) {
		if strings.Contains(n, ".tmp-") {
			t.Fatalf("temp left: %s", n)
		}
	}
}

func TestWriteConfig_StateIsExplicitForEveryOutcome(t *testing.T) {
	// success
	_, p := tmpCfg(t, "a: 1\n", 0o640)
	if w, err := WriteConfig(p, []byte("a: 1\n"), []byte("a: 2\n"), FileOps{}); err != nil || w.State != StateReplaced {
		t.Fatalf("success: %v %v", w.State, err)
	}
	// failure before replacement: rename fails
	_, p = tmpCfg(t, "a: 1\n", 0o640)
	ops := DefaultFileOps()
	ops.Rename = func(string, string) error { return errors.New("no") }
	if w, err := WriteConfig(p, []byte("a: 1\n"), []byte("a: 2\n"), ops); err == nil || w.State != StateUnchanged {
		t.Fatalf("rename failure: %v %v", w.State, err)
	}
	// concurrent modification: unchanged (the other edit stands)
	_, p = tmpCfg(t, "a: 1\n", 0o640)
	ops = DefaultFileOps()
	ops.BeforeRename = func(path string) { _ = os.WriteFile(path, []byte("b: 9\n"), 0o640) }
	if w, err := WriteConfig(p, []byte("a: 1\n"), []byte("a: 2\n"), ops); !errors.Is(err, ErrConcurrentModification) || w.State != StateUnchanged {
		t.Fatalf("concurrent: %v %v", w.State, err)
	}
	// symlink refused before anything happens
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	_ = os.WriteFile(real, []byte("a: 1\n"), 0o600)
	link := filepath.Join(dir, "link")
	_ = os.Symlink(real, link)
	if w, err := WriteConfig(link, []byte("a: 1\n"), []byte("a: 2\n"), FileOps{}); err == nil || w.State != StateUnchanged {
		t.Fatalf("symlink: %v %v", w.State, err)
	}
}

func TestWriteConfig_VerifyFailureThenSuccessfulRestore_IsStateRestored(t *testing.T) {
	_, p := tmpCfg(t, "a: 1\n", 0o640)
	ops := DefaultFileOps()
	n := 0
	ops.Rename = func(o, nw string) error {
		n++
		if err := os.Rename(o, nw); err != nil {
			return err
		}
		if n == 1 {
			return os.WriteFile(nw, []byte("garbage"), 0o640)
		}
		return nil
	}
	w, err := WriteConfig(p, []byte("a: 1\n"), []byte("a: 2\n"), ops)
	if !errors.Is(err, ErrVerifyFailed) || w.State != StateRestored {
		t.Fatalf("%v %v", w.State, err)
	}
	if b, _ := os.ReadFile(p); string(b) != "a: 1\n" {
		t.Fatalf("original not restored: %q", b)
	}
}

func TestWriteConfig_VerifyFailureAndFailedRestore_IsIndeterminateAndPointsAtTheBackup(t *testing.T) {
	_, p := tmpCfg(t, "a: 1\n", 0o640)
	ops := DefaultFileOps()
	n := 0
	ops.Rename = func(o, nw string) error {
		n++
		if n == 1 { // the replacement lands, then is corrupted
			if err := os.Rename(o, nw); err != nil {
				return err
			}
			return os.WriteFile(nw, []byte("garbage"), 0o640)
		}
		return errors.New("the restore rename fails too")
	}
	w, err := WriteConfig(p, []byte("a: 1\n"), []byte("a: 2\n"), ops)
	if !errors.Is(err, ErrVerifyFailed) || w.State != StateIndeterminate {
		t.Fatalf("%v %v", w.State, err)
	}
	if !strings.Contains(err.Error(), w.BackupPath) || !strings.Contains(err.Error(), "restore it manually") {
		t.Fatalf("the message must name the backup: %q", err)
	}
	if strings.Contains(err.Error(), "unchanged") || strings.Contains(err.Error(), "not updated") {
		t.Fatal("an indeterminate state must never be described as unchanged")
	}
	if bk, _ := os.ReadFile(w.BackupPath); string(bk) != "a: 1\n" {
		t.Fatal("the backup must still hold the original")
	}
}

// The replacement must be built in the SAME directory as the target: only then is the rename
// atomic and does it keep the target's filesystem, owner and permission semantics.
func TestWriteConfig_TemporaryFileLivesInTheConfigDirectory_RenameStaysWithinIt(t *testing.T) {
	dir, p := tmpCfg(t, "a: 1\n", 0o640)
	ops := DefaultFileOps()
	var sawTemp, renames int
	ops.BeforeRename = func(string) {
		ents, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range ents {
			if strings.HasPrefix(e.Name(), ".dso.yaml.tmp-") {
				sawTemp++
			}
		}
	}
	inner := ops.Rename
	ops.Rename = func(o, n string) error {
		renames++
		if filepath.Dir(o) != dir || filepath.Dir(n) != dir {
			t.Fatalf("rename crosses directories: %q -> %q (config directory %q)", o, n, dir)
		}
		return inner(o, n)
	}
	if _, err := WriteConfig(p, []byte("a: 1\n"), []byte("a: 2\n"), ops); err != nil {
		t.Fatal(err)
	}
	if sawTemp != 1 {
		t.Fatalf("expected exactly one temporary file in the config directory before the rename, saw %d", sawTemp)
	}
	if renames == 0 {
		t.Fatal("no rename observed")
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 2 { // dso.yaml and its backup, no temp left
		t.Fatalf("leftover files: %v", ents)
	}
}
