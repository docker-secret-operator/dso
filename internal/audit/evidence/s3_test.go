//go:build unix

package evidence

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/docker-secret-operator/dso/internal/audit/evidence/s3test"
	"github.com/docker-secret-operator/dso/internal/securefs/securefstest"
)

func s3Fixture(t *testing.T) (*s3test.Server, *S3, S3Config) {
	t.Helper()
	// An ambient AWS identity that must never be used.
	t.Setenv("AWS_ACCESS_KEY_ID", "AMBIENT")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "ambient")
	srv := s3test.New()
	t.Cleanup(srv.Close)
	cred := filepath.Join(securefstest.TempDir(t), "cred.json")
	if err := os.WriteFile(cred, []byte(`{"access_key_id":"SYNTHETIC","secret_access_key":"synthetic"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c := S3Config{Endpoint: srv.URL, Region: "us-east-1", Bucket: "evidence", Prefix: "dso", CredentialsFile: cred, PathStyle: true}
	s, err := NewS3(c)
	if err != nil {
		t.Fatal(err)
	}
	return srv, s, c
}

func TestS3_ConditionalCreateAndHistory(t *testing.T) {
	srv, s, _ := s3Fixture(t)
	ctx, ledger := context.Background(), [16]byte{1}
	for n := uint64(1); n <= 3; n++ {
		if err := s.Put(ctx, ledger, n, []byte{byte(n)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Put(ctx, ledger, 2, []byte("other")); !errors.Is(err, ErrExists) {
		t.Fatalf("overwrite: %v", err)
	}
	srv.Set(func(s *s3test.Server) { s.PageSize = 1 })
	es, err := s.List(ctx, ledger, 2)
	if err != nil || len(es) != 2 || es[0].Number != 2 || es[1].Number != 3 || es[0].Data[0] != 2 {
		t.Fatalf("%+v %v", es, err)
	}
	for _, r := range srv.Requests {
		if strings.Contains(r, "AMBIENT") {
			t.Fatalf("ambient credentials used: %s", r)
		}
	}
}

func TestS3_EveryVersionAndDeleteMarkerShows(t *testing.T) {
	srv, s, _ := s3Fixture(t)
	ctx, ledger := context.Background(), [16]byte{1}
	if err := s.Put(ctx, ledger, 1, []byte("real")); err != nil {
		t.Fatal(err)
	}
	key := srv.Keys()[0]
	srv.Overwrite(key, []byte("forged"))
	if _, err := Find(ctx, s, ledger, 1); !errors.Is(err, ErrConflict) {
		t.Fatalf("overwritten: %v", err)
	}
	if err := s.Put(ctx, ledger, 2, []byte("two")); err != nil {
		t.Fatal(err)
	}
	srv.Delete(srv.Keys()[1])
	if _, err := Find(ctx, s, ledger, 2); !errors.Is(err, ErrConflict) {
		t.Fatalf("deleted: %v", err)
	}
	srv.Overwrite("dso/01000000000000000000000000000000/latest", []byte("x"))
	if _, err := s.List(ctx, ledger, 1); !errors.Is(err, ErrMalformed) {
		t.Fatalf("stray object: %v", err)
	}
}

func TestS3_OutcomeClassification(t *testing.T) {
	srv, s, _ := s3Fixture(t)
	ctx, ledger := context.Background(), [16]byte{1}
	srv.Set(func(s *s3test.Server) { s.LoseResponse = true })
	if err := s.Put(ctx, ledger, 1, []byte("x")); !errors.Is(err, ErrUnknown) {
		t.Fatalf("lost response: %v", err)
	}
	before := len(srv.Requests)
	srv.Set(func(s *s3test.Server) { s.LoseResponse, s.Down = false, true })
	if err := s.Put(ctx, ledger, 2, []byte("x")); !errors.Is(err, ErrUnknown) || len(srv.Requests) != before+1 {
		t.Fatalf("server error: %v after %d requests (no blind retry)", err, len(srv.Requests)-before)
	}
	if _, err := s.List(ctx, ledger, 1); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("list: %v", err)
	}
	srv.Set(func(s *s3test.Server) { s.Down = false })
	if err := s.Put(ctx, ledger, 3, make([]byte, maxObjectBytes+1)); !errors.Is(err, ErrMalformed) {
		t.Fatalf("oversize: %v", err)
	}
	srv.Overwrite(s.key(ledger, 4), make([]byte, maxObjectBytes+1))
	if _, err := s.List(ctx, ledger, 4); !errors.Is(err, ErrMalformed) {
		t.Fatalf("oversize read: %v", err)
	}
}

func TestS3_CheckReportsMissingCapabilities(t *testing.T) {
	srv, s, _ := s3Fixture(t)
	p, err := s.Check(context.Background())
	if err != nil || !p.ConditionalPut || !p.Versioning || p.ComplianceLockDays != 30 {
		t.Fatalf("%+v %v", p, err)
	}
	srv.Set(func(s *s3test.Server) { s.IgnoreConditional, s.VersioningOff, s.NoLock = true, true, true })
	p, err = s.Check(context.Background())
	if err != nil || p.ConditionalPut || p.Versioning || p.ComplianceLockDays != 0 {
		t.Fatalf("%+v %v", p, err)
	}
}

func TestS3_ConfigurationRefusals(t *testing.T) {
	_, _, good := s3Fixture(t)
	for name, edit := range map[string]func(*S3Config){
		"plain http off loopback": func(c *S3Config) { c.Endpoint = "http://example.invalid" },
		"http by name":            func(c *S3Config) { c.Endpoint = "http://localhost:1" },
		"userinfo":                func(c *S3Config) { c.Endpoint = "https://a:b@example.invalid" },
		"no credentials":          func(c *S3Config) { c.CredentialsFile = "" },
		"traversal prefix":        func(c *S3Config) { c.Prefix = "a/../b" },
		"no bucket":               func(c *S3Config) { c.Bucket = "" },
	} {
		c := good
		edit(&c)
		if _, err := NewS3(c); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if err := os.Chmod(good.CredentialsFile, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := NewS3(good); err == nil {
		t.Error("readable credentials accepted")
	}
}
