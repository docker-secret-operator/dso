package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/docker-secret-operator/dso/internal/auditgate"
	"github.com/docker-secret-operator/dso/internal/securefs/securefstest"
	"github.com/docker-secret-operator/dso/pkg/api"
	"go.uber.org/zap"
)

func TestCentralRPC_NeedsPrivilegeAndANonRestrictedMode(t *testing.T) {
	srv := &AgentServer{Logger: zap.NewNop(), ModeFunc: func() auditgate.Mode { return auditgate.ModeReadyFoundation }}
	call := func(c *agentConn) []error {
		return []error{c.CentralGet(&api.CentralGetRequest{Instance: "main"}, &api.CentralGetResponse{}),
			c.CentralRollback(&api.CentralRollbackRequest{Instance: "main", ToVersion: 1}, &api.CentralRollbackResponse{})}
	}
	for name, err := range call(&agentConn{srv: srv, auditUser: "dso-member", tier: tierRestricted}) {
		if err == nil {
			t.Error("unprivileged peer allowed", name)
		}
	}
	srv.ModeFunc = func() auditgate.Mode { return auditgate.ModeRestricted }
	for name, err := range call(&agentConn{srv: srv, auditUser: "root", tier: tierPrivileged}) {
		if err == nil || !strings.Contains(err.Error(), "restricted") {
			t.Error("restricted mode allowed", name, err)
		}
	}
}

func TestConfigTrust_RefusesWritableOrLinkedConfiguration(t *testing.T) {
	dir := securefstest.TempDir(t)
	good := filepath.Join(dir, "dso.yaml")
	if err := os.WriteFile(good, []byte("x: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ConfigTrust(good); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.yaml")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}
	if ConfigTrust(link) == nil {
		t.Error("symlink trusted")
	}
	if err := os.Chmod(good, 0o622); err != nil {
		t.Fatal(err)
	}
	if ConfigTrust(good) == nil {
		t.Error("writable file trusted")
	}
}
