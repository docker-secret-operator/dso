package cli

import (
	"encoding/json"
	"os"
	"regexp"
	"testing"
)

func TestDockerfileCMDNamesARealCommand(t *testing.T) {
	b, err := os.ReadFile("../../Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^CMD (\[.*\])$`).FindSubmatch(b)
	if m == nil {
		t.Fatal("no exec-form CMD")
	}
	var args []string
	if err := json.Unmarshal(m[1], &args); err != nil {
		t.Fatal(err)
	}
	root := NewRootCmd()
	if c, _, err := root.Find(args); err != nil || c == root {
		t.Fatalf("CMD %v is not a command: %v", args, err)
	}
}
