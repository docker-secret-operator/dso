package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRemovedSecretDriver_ConfigurationIsAnsweredExplicitly(t *testing.T) {
	var warn bytes.Buffer
	if err := checkRemovedDriverFlag(false, "", &warn); err != nil || warn.Len() != 0 {
		t.Fatal(err, warn.String())
	}
	if err := checkRemovedDriverFlag(true, legacyDriverSocket, &warn); err != nil || !strings.Contains(warn.String(), "no longer supported") {
		t.Fatal(err, warn.String())
	}
	sock := filepath.Join(t.TempDir(), "d.sock")
	cmd := NewAgentCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--driver-socket", sock})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Fatal(err)
	}
	if _, err := os.Lstat(sock); !os.IsNotExist(err) {
		t.Fatal("a driver socket was created")
	}
	if f := NewAgentCmd().Flags().Lookup("driver-socket"); f == nil || !f.Hidden {
		t.Fatal("the removed flag must stay hidden")
	}
}

// The endpoint must not come back: no production source serves or names it.
func TestRemovedSecretDriver_EndpointCannotBeActivated(t *testing.T) {
	for _, dir := range []string{"..", filepath.Join("..", "..", "pkg"), filepath.Join("..", "..", "cmd")} {
		err := filepath.Walk(dir, func(path string, fi os.FileInfo, err error) error {
			if err != nil || fi.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			b, err := os.ReadFile(path) // #nosec G304 -- repository sources
			for _, banned := range []string{"SecretDriver.Get", "StartDriverServer", "DockerV2Secret"} {
				if strings.Contains(string(b), banned) {
					t.Errorf("%s contains %q", path, banned)
				}
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
