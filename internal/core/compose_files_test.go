package core

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// Several files are merged by docker compose itself; DSO must still see the
// secrets, variables and ports as written.
func TestReadComposeFiles_Merge(t *testing.T) {
	if exec.Command("docker", "compose", "version").Run() != nil {
		t.Skip("needs the docker compose CLI (no daemon)")
	}
	t.Chdir(t.TempDir()) // compose files are given relative to the working directory
	write := func(name, body string) string {
		if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return name
	}
	a := write("a.yml", "services:\n  web:\n    image: nginx\n    ports: [\"127.0.0.1:8080:80\"]\n    volumes: [\"./data:/data\"]\n")
	b := write("b.yml", "services:\n  web:\n    environment: [\"TOKEN=dsofile://app/token\", \"PW=${DB_PASSWORD}\"]\n    ports: [\"8443:443\"]\n  extra:\n    image: redis\n    profiles: [debug]\n")

	out, err := ReadComposeFiles([]string{a, b})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"TOKEN=dsofile://app/token", "PW=${DB_PASSWORD}", "source: ./data", "extra:", "debug", `published: "8443"`, `published: "8080"`} {
		if !strings.Contains(string(out), want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	// compose adds its default port mode, which would disable the DSO proxy
	if strings.Contains(string(out), "mode: ingress") {
		t.Errorf("default port mode kept:\n%s", out)
	}
}
