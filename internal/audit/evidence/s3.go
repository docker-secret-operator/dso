//go:build unix

package evidence

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/docker-secret-operator/dso/internal/securefs"
)

// Bounds on what a remote store may make this process do.
const (
	maxObjectBytes = 4096
	maxListPages   = 100
	maxListEntries = 20000
	defaultTimeout = 15 * time.Second
)

// ErrMalformed: the store returned something that is not a checkpoint object.
var ErrMalformed = errors.New("evidence: malformed store response")

// S3Config locates a bucket. Credentials come only from CredentialsFile: the
// ambient AWS environment, profiles and instance roles are never consulted.
type S3Config struct {
	Endpoint        string `json:"endpoint,omitempty"` // empty: AWS S3 for Region
	Region          string `json:"region"`
	Bucket          string `json:"bucket"`
	Prefix          string `json:"prefix"`
	CredentialsFile string `json:"credentials_file"`
	CAFile          string `json:"ca_file,omitempty"`
	PathStyle       bool   `json:"path_style,omitempty"`
	// IndependentAdministration is the operator's declaration. It cannot be verified here.
	IndependentAdministration bool `json:"operator_declares_independent_administration,omitempty"`
}

type s3Credentials struct {
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key"`
	SessionToken    string `json:"session_token,omitempty"`
}

// S3 is a Store on an S3 or S3-compatible bucket.
type S3 struct {
	c      S3Config
	client *s3.Client
}

// NewS3 validates the configuration and reads the private credentials file.
// Plain HTTP is accepted for a loopback address only, and certificate
// verification cannot be turned off.
func NewS3(c S3Config) (*S3, error) {
	if c.Region == "" || c.Bucket == "" || c.CredentialsFile == "" {
		return nil, errors.New("evidence: region, bucket and credentials file are required")
	}
	if strings.HasPrefix(c.Prefix, "/") || strings.Contains(c.Prefix, "..") {
		return nil, errors.New("evidence: invalid prefix")
	}
	if c.Endpoint != "" {
		u, err := url.Parse(c.Endpoint)
		if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" {
			return nil, errors.New("evidence: invalid endpoint")
		}
		ip := net.ParseIP(u.Hostname())
		loopbackHTTP := u.Scheme == "http" && ip != nil && ip.IsLoopback()
		if u.Scheme != "https" && !loopbackHTTP {
			return nil, errors.New("evidence: the endpoint must use https")
		}
	}
	raw, err := securefs.ReadPrivateFile(c.CredentialsFile, 4096)
	if err != nil {
		return nil, fmt.Errorf("evidence: credentials file: %w", err)
	}
	var cred s3Credentials
	if err := json.Unmarshal(raw, &cred); err != nil || cred.AccessKeyID == "" || cred.SecretAccessKey == "" {
		return nil, errors.New("evidence: credentials file must be a JSON object with access_key_id and secret_access_key") // never quoted
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	if c.CAFile != "" {
		pem, err := os.ReadFile(c.CAFile) // #nosec G304 -- operator-named CA bundle recorded at activation
		if err != nil {
			return nil, fmt.Errorf("evidence: CA file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("evidence: CA file holds no certificate")
		}
		transport.TLSClientConfig.RootCAs = pool
	}
	opts := s3.Options{
		Region:       c.Region,
		Credentials:  credentials.NewStaticCredentialsProvider(cred.AccessKeyID, cred.SecretAccessKey, cred.SessionToken),
		UsePathStyle: c.PathStyle,
		// One attempt: a write whose response is lost is reconciled by reading, never repeated blindly.
		RetryMaxAttempts: 1,
		HTTPClient: &http.Client{Transport: transport, Timeout: defaultTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	}
	if c.Endpoint != "" {
		opts.BaseEndpoint = aws.String(c.Endpoint)
	}
	return &S3{c: c, client: s3.New(opts)}, nil
}

// Capabilities reports only what configuration declares; Probe checks the rest.
func (s *S3) Capabilities() Capabilities {
	return Capabilities{Independent: s.c.IndependentAdministration, ConditionalPut: true}
}

func (s *S3) dir(ledger [16]byte) string {
	p := strings.Trim(s.c.Prefix, "/")
	if p != "" {
		p += "/"
	}
	return p + hex.EncodeToString(ledger[:]) + "/"
}

func (s *S3) key(ledger [16]byte, number uint64) string {
	return fmt.Sprintf("%s%020d.ckpt", s.dir(ledger), number)
}

func status(err error) int {
	var re *smithyhttp.ResponseError
	if errors.As(err, &re) {
		return re.HTTPStatusCode()
	}
	return 0
}

func (s *S3) put(ctx context.Context, key string, data []byte) error {
	sum := sha256.Sum256(data)
	_, err := s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(s.c.Bucket), Key: aws.String(key), Body: bytes.NewReader(data),
		ContentLength: aws.Int64(int64(len(data))), IfNoneMatch: aws.String("*"),
		ChecksumSHA256: aws.String(base64.StdEncoding.EncodeToString(sum[:])),
	})
	if err == nil {
		return nil
	}
	switch code := status(err); {
	case code == http.StatusPreconditionFailed:
		return ErrExists
	case code >= 400 && code < 500 && code != http.StatusConflict && code != http.StatusRequestTimeout:
		return fmt.Errorf("%w: the store refused the write (HTTP %d)", ErrUnavailable, code)
	}
	return fmt.Errorf("%w: %v", ErrUnknown, err)
}

// Put creates the object only if the key is free (If-None-Match: *).
func (s *S3) Put(ctx context.Context, ledger [16]byte, number uint64, data []byte) error {
	if len(data) > maxObjectBytes {
		return fmt.Errorf("%w: checkpoint too large", ErrMalformed)
	}
	return s.put(ctx, s.key(ledger, number), data)
}

// List returns every version of every object from the given number, including
// delete markers (as empty versions), so that removal or replacement shows.
func (s *S3) List(ctx context.Context, ledger [16]byte, from uint64) ([]Entry, error) {
	dir := s.dir(ledger)
	in := &s3.ListObjectVersionsInput{Bucket: aws.String(s.c.Bucket), Prefix: aws.String(dir), MaxKeys: aws.Int32(1000)}
	if from > 1 {
		in.KeyMarker = aws.String(s.key(ledger, from-1))
	}
	var out []Entry
	number := func(key string) (uint64, error) {
		name, ok := strings.CutSuffix(strings.TrimPrefix(key, dir), ".ckpt")
		n, err := strconv.ParseUint(name, 10, 64)
		if !ok || err != nil || len(name) != 20 || n == 0 || !strings.HasPrefix(key, dir) {
			return 0, fmt.Errorf("%w: unexpected object under the evidence prefix", ErrMalformed)
		}
		return n, nil
	}
	for page := 0; ; page++ {
		if page >= maxListPages {
			return nil, fmt.Errorf("%w: too many pages", ErrMalformed)
		}
		res, err := s.client.ListObjectVersions(ctx, in)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
		}
		for _, m := range res.DeleteMarkers {
			n, err := number(aws.ToString(m.Key))
			if err != nil {
				return nil, err
			}
			if n >= from {
				out = append(out, Entry{Number: n, StoredAt: aws.ToTime(m.LastModified)})
			}
		}
		for _, v := range res.Versions {
			n, err := number(aws.ToString(v.Key))
			if err != nil {
				return nil, err
			}
			if n < from {
				continue
			}
			data, err := s.get(ctx, aws.ToString(v.Key), aws.ToString(v.VersionId))
			if err != nil {
				return nil, err
			}
			out = append(out, Entry{Number: n, Data: data, StoredAt: aws.ToTime(v.LastModified)})
			if len(out) > maxListEntries {
				return nil, fmt.Errorf("%w: too many objects; verify from a later trusted checkpoint", ErrMalformed)
			}
		}
		if !aws.ToBool(res.IsTruncated) {
			break
		}
		if aws.ToString(res.NextKeyMarker) == "" {
			return nil, fmt.Errorf("%w: truncated listing without a continuation", ErrMalformed)
		}
		in.KeyMarker, in.VersionIdMarker = res.NextKeyMarker, res.NextVersionIdMarker
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Number < out[j].Number })
	return out, nil
}

func (s *S3) get(ctx context.Context, key, version string) ([]byte, error) {
	in := &s3.GetObjectInput{Bucket: aws.String(s.c.Bucket), Key: aws.String(key)}
	if version != "" && version != "null" {
		in.VersionId = aws.String(version)
	}
	res, err := s.client.GetObject(ctx, in)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(res.Body, maxObjectBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if len(b) > maxObjectBytes {
		return nil, fmt.Errorf("%w: object too large", ErrMalformed)
	}
	return b, nil
}

// Probe is what the bucket was observed to do. None of it shows that the bucket
// is administered independently of this host.
type Probe struct {
	ConditionalPut     bool `json:"conditional_put_refuses_overwrite"`
	Versioning         bool `json:"versioning_enabled"`
	ComplianceLockDays int  `json:"object_lock_compliance_days"` // 0: not reported
}

// Check writes a probe object twice under <prefix>probe/ and reads the bucket's
// versioning and Object Lock settings.
func (s *S3) Check(ctx context.Context) (Probe, error) {
	var p Probe
	var r [16]byte
	if _, err := rand.Read(r[:]); err != nil {
		return p, err
	}
	prefix := strings.Trim(s.c.Prefix, "/")
	if prefix != "" {
		prefix += "/"
	}
	key := prefix + "probe/" + hex.EncodeToString(r[:])
	if err := s.put(ctx, key, []byte("first")); err != nil {
		return p, fmt.Errorf("evidence: probe write: %w", err)
	}
	switch err := s.put(ctx, key, []byte("second")); {
	case errors.Is(err, ErrExists):
		p.ConditionalPut = true
	case err != nil:
		return p, fmt.Errorf("evidence: probe overwrite: %w", err)
	}
	v, err := s.client.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: aws.String(s.c.Bucket)})
	if err != nil {
		return p, fmt.Errorf("%w: reading versioning: %v", ErrUnavailable, err)
	}
	p.Versioning = v.Status == types.BucketVersioningStatusEnabled
	l, err := s.client.GetObjectLockConfiguration(ctx, &s3.GetObjectLockConfigurationInput{Bucket: aws.String(s.c.Bucket)})
	if err != nil {
		if code := status(err); code >= 400 && code < 500 {
			return p, nil // not configured or not readable: reported as absent
		}
		return p, fmt.Errorf("%w: reading object lock: %v", ErrUnavailable, err)
	}
	if c := l.ObjectLockConfiguration; c != nil && c.ObjectLockEnabled == types.ObjectLockEnabledEnabled &&
		c.Rule != nil && c.Rule.DefaultRetention != nil && c.Rule.DefaultRetention.Mode == types.ObjectLockRetentionModeCompliance {
		p.ComplianceLockDays = int(aws.ToInt32(c.Rule.DefaultRetention.Days) + 365*aws.ToInt32(c.Rule.DefaultRetention.Years))
	}
	return p, nil
}
