//go:build dsosynthetic && dsotest

package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/pkg/api"
	"github.com/docker-secret-operator/dso/pkg/vault"
)

const vaultSynthetic = "synthetic-vault-value-7f3a"

// vaultFixture is a disposable vault under a temporary HOME plus, when v2 is true, a writer able to
// authorize. close returns the verified records and fails if a value reached the ledger.
func vaultFixture(t *testing.T, v2 bool) (*AgentServer, func() []audit.Record) {
	t.Helper()
	s, _ := newAuthzTestServer(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("DSO_MASTER_KEY", "")
	if err := vault.InitDefault(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "audit.jsonl")
	if err := audit.InitializeLedger(p); err != nil {
		t.Fatal(err)
	}
	d, err := audit.OpenSynthetic(p, nil)
	if err != nil {
		t.Fatal(err)
	}
	if v2 {
		if err := audit.ActivateSyntheticV2(d); err != nil {
			t.Fatal(err)
		}
	}
	rec, err := audit.NewRecorder(d, audit.RecorderOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rec.Start()
	audit.SetDurable(d)
	audit.AllowSecretsForTest(false)
	t.Cleanup(func() { audit.AllowSecretsForTest(true); audit.SetDurable(nil) })
	return s, func() []audit.Record {
		if err := rec.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		audit.SetDurable(nil)
		recs, err := audit.ReadVerified(p)
		if err != nil {
			t.Fatal(err)
		}
		_ = d.Close()
		raw, _ := os.ReadFile(p)
		if strings.Contains(string(raw), vaultSynthetic) {
			t.Fatal("secret value in the ledger")
		}
		return recs
	}
}

func vaultRecords(recs []audit.Record) []string {
	var out []string
	for _, r := range recs {
		if r.Event == audit.SecretAuthorizationEvent || r.Event == audit.SecretOutcomeEvent {
			out = append(out, r.Status+" "+r.Container+" "+r.User+" "+r.Provider+"/"+r.Secret)
		}
	}
	return out
}

func TestSecretEnforced_VaultOperationsAreAuthorizedAndAttributed(t *testing.T) {
	s, done := vaultFixture(t, true)
	c := &agentConn{srv: s, auditUser: "root", tier: tierPrivileged}

	var set api.VaultSetResponse
	if err := c.VaultSet(&api.VaultSetRequest{Project: "app", Path: "db", Value: vaultSynthetic}, &set); err != nil || set.Error != "" {
		t.Fatal(err, set.Error)
	}
	var get api.VaultGetResponse
	if err := c.VaultGet(&api.VaultGetRequest{Project: "app", Path: "db"}, &get); err != nil || get.Value != vaultSynthetic {
		t.Fatal(err, get.Error)
	}
	var list api.VaultListResponse
	if err := c.VaultList(&api.VaultListRequest{Project: "app"}, &list); err != nil || strings.Join(list.Paths, ",") != "db" {
		t.Fatal(err, list.Error, list.Paths)
	}
	var missing api.VaultDeleteResponse
	if err := c.VaultDelete(&api.VaultDeleteRequest{Project: "app", Path: "absent"}, &missing); err != nil || !missing.NotFound || missing.Error == "" {
		t.Fatalf("%v %+v", err, missing)
	}
	var del api.VaultDeleteResponse
	if err := c.VaultDelete(&api.VaultDeleteRequest{Project: "app", Path: "db"}, &del); err != nil || del != (api.VaultDeleteResponse{}) {
		t.Fatalf("%v %+v", err, del)
	}
	got := strings.Join(vaultRecords(done()), "\n")
	want := strings.Join([]string{
		"authorized vault:set root app/db", "delivered vault:set root app/db",
		"authorized vault:get root app/db", "acquired vault:get root app/db",
		"authorized vault:list root app/*", "acquired vault:list root app/*",
		"authorized vault:delete root app/absent", "acquisition_failed vault:delete root app/absent",
		"authorized vault:delete root app/db", "delivered vault:delete root app/db",
	}, "\n")
	if got != want {
		t.Fatalf("records:\n%s", got)
	}
}

// Without a writer able to authorize, nothing is opened, returned or changed. The vault is made
// unreadable so that an attempt to open it before authorization would surface as a different error.
func TestSecretEnforced_VaultIsNotOpenedWithoutAuthorization(t *testing.T) {
	s, done := vaultFixture(t, false)
	c := &agentConn{srv: s, auditUser: "root", tier: tierPrivileged}
	file := filepath.Join(os.Getenv("HOME"), ".dso", "vault.enc")
	garbage := []byte("not a vault")
	if err := os.WriteFile(file, garbage, 0o600); err != nil {
		t.Fatal(err)
	}
	var get api.VaultGetResponse
	var set api.VaultSetResponse
	var list api.VaultListResponse
	var del api.VaultDeleteResponse
	_ = c.VaultGet(&api.VaultGetRequest{Project: "app", Path: "db"}, &get)
	_ = c.VaultSet(&api.VaultSetRequest{Project: "app", Path: "db", Value: vaultSynthetic}, &set)
	_ = c.VaultList(&api.VaultListRequest{Project: "app"}, &list)
	_ = c.VaultDelete(&api.VaultDeleteRequest{Project: "app", Path: "db"}, &del)
	for _, e := range []string{get.Error, set.Error, list.Error, del.Error} {
		if !strings.Contains(e, audit.ErrSecretNotAuthorized.Error()) {
			t.Fatalf("not refused by authorization: %q", e)
		}
	}
	if get.Value != "" || list.Paths != nil {
		t.Fatal("released without authorization")
	}
	if b, _ := os.ReadFile(file); string(b) != string(garbage) {
		t.Fatal("vault modified")
	}
	if r := vaultRecords(done()); len(r) != 0 {
		t.Fatal(r)
	}
}

func TestSecretEnforced_VaultMutationNeedsPrivilege(t *testing.T) {
	s, done := vaultFixture(t, true)
	c := &agentConn{srv: s, auditUser: "dso-member", tier: tierRestricted}
	if err := c.VaultDelete(&api.VaultDeleteRequest{Project: "app", Path: "db"}, &api.VaultDeleteResponse{}); err == nil {
		t.Fatal("restricted peer deleted")
	}
	if err := c.VaultGet(&api.VaultGetRequest{Project: "app", Path: "db"}, &api.VaultGetResponse{}); err == nil {
		t.Fatal("restricted peer read")
	}
	if r := vaultRecords(done()); len(r) != 0 {
		t.Fatal(r)
	}
}

func TestSecretEnforced_VaultConcurrentMutationsLoseNothing(t *testing.T) {
	s, done := vaultFixture(t, true)
	c := &agentConn{srv: s, auditUser: "root", tier: tierPrivileged}
	names := []string{"a", "b", "c", "d", "e", "f"}
	for _, n := range names {
		var r api.VaultSetResponse
		if err := c.VaultSet(&api.VaultSetRequest{Project: "app", Path: "old-" + n, Value: vaultSynthetic}, &r); err != nil || r.Error != "" {
			t.Fatal(err, r.Error)
		}
	}
	var wg sync.WaitGroup
	for _, n := range names {
		wg.Add(4)
		go func() {
			defer wg.Done()
			var r api.VaultSetResponse
			if err := c.VaultSet(&api.VaultSetRequest{Project: "app", Path: "new-" + n, Value: vaultSynthetic}, &r); err != nil || r.Error != "" {
				t.Error(err, r.Error)
			}
		}()
		go func() {
			defer wg.Done()
			var r api.VaultDeleteResponse
			if err := c.VaultDelete(&api.VaultDeleteRequest{Project: "app", Path: "old-" + n}, &r); err != nil || r.Error != "" {
				t.Error(err, r.Error)
			}
		}()
		go func() {
			defer wg.Done()
			var r api.VaultListResponse
			if err := c.VaultList(&api.VaultListRequest{Project: "app"}, &r); err != nil || r.Error != "" {
				t.Error(err, r.Error)
			}
		}()
		go func() {
			defer wg.Done()
			var r api.VaultGetResponse
			_ = c.VaultGet(&api.VaultGetRequest{Project: "app", Path: "new-" + n}, &r)
		}()
	}
	wg.Wait()
	var list api.VaultListResponse
	_ = c.VaultList(&api.VaultListRequest{Project: "app"}, &list)
	if got := strings.Join(list.Paths, ","); got != "new-a,new-b,new-c,new-d,new-e,new-f" {
		t.Fatal("lost update:", got, list.Error)
	}
	done()
}
