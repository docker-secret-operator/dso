//go:build dsosynthetic && dsotest

package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/pkg/api"
)

// The production release boundary over a real writer on a disposable synthetic ledger.
func TestSecretEnforced_AgentReleaseOnASyntheticLedger(t *testing.T) {
	for _, v2 := range []bool{true, false} {
		for _, cached := range []bool{true, false} {
			s, _ := newAuthzTestServer(t)
			if cached {
				s.Cache.Set("files:allowed", map[string]string{"value": syntheticAllowed})
				s.Store = nil // a cache hit touches no provider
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
			resp := &api.AgentResponse{}
			err = s.getSecret(&api.AgentRequest{Provider: "files", Secret: "allowed"}, resp, "uid:1000")
			// the driver socket has no authenticated caller: denied even on a writer that could authorize
			driver := &api.AgentResponse{}
			audit.AllowSecretsForTest(false)
			if derr := s.GetSecret(&api.AgentRequest{Provider: "files", Secret: "allowed"}, driver); !errors.Is(derr, errAuditModeRefused) || driver.Data != nil {
				t.Fatal("driver released a secret:", derr)
			}
			audit.AllowSecretsForTest(true)
			if cerr := rec.Close(context.Background()); cerr != nil {
				t.Fatal(cerr)
			}
			audit.SetDurable(nil)
			recs, rerr := audit.ReadVerified(p)
			if rerr != nil {
				t.Fatal(rerr)
			}
			_ = d.Close()
			var got []string
			ids := map[string]bool{}
			for _, r := range recs {
				if r.Event == audit.SecretAuthorizationEvent || r.Event == audit.SecretOutcomeEvent {
					got = append(got, r.Event+"/"+r.Status+"/"+r.User+"/"+r.Secret)
					ids[r.OperationID] = true
				}
			}
			raw, _ := os.ReadFile(p)
			if strings.Contains(string(raw), syntheticAllowed) {
				t.Fatal("secret value in the ledger")
			}
			if !v2 {
				if !errors.Is(err, errAuditModeRefused) || resp.Data != nil || len(got) != 0 {
					t.Fatal("v1 ledger released a secret:", err, got)
				}
				continue
			}
			want := "secret_authorization/authorized/uid:1000/allowed,secret_outcome/acquired/uid:1000/allowed"
			if err != nil || resp.Data["value"] != syntheticAllowed || strings.Join(got, ",") != want || len(ids) != 1 {
				t.Fatalf("cached=%v err=%v records=%v", cached, err, got)
			}
		}
	}
}
