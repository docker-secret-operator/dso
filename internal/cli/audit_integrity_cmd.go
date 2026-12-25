package cli

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.uber.org/zap"

	"github.com/docker-secret-operator/dso/internal/agent"
	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/internal/audit/checkpoint"
	"github.com/docker-secret-operator/dso/internal/audit/evidence"
	"github.com/docker-secret-operator/dso/internal/audit/integrity"
	"github.com/docker-secret-operator/dso/internal/auditgate"
	"github.com/docker-secret-operator/dso/internal/securefs"
)

// Exit statuses of `dso audit integrity verify`.
var integrityExit = map[integrity.Verdict]int{
	integrity.VerdictStale: 20, integrity.VerdictMissing: 21, integrity.VerdictConflict: 22,
	integrity.VerdictRollback: 23, integrity.VerdictInvalid: 24, integrity.VerdictUnavailable: 25,
}

func parsePublicKey(s string) (ed25519.PublicKey, error) {
	b, err := hex.DecodeString(strings.TrimSpace(s))
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, errors.New("a public key is 64 hexadecimal characters")
	}
	return b, nil
}

func backendFlags(cmd *cobra.Command, c *evidence.S3Config) {
	f := cmd.Flags()
	f.StringVar(&c.Endpoint, "endpoint", "", "S3-compatible endpoint (https; empty for AWS S3)")
	f.StringVar(&c.Region, "region", "", "region")
	f.StringVar(&c.Bucket, "bucket", "", "evidence bucket")
	f.StringVar(&c.Prefix, "prefix", "dso", "object prefix")
	f.StringVar(&c.CredentialsFile, "credentials-file", "", "private JSON file with access_key_id and secret_access_key")
	f.StringVar(&c.CAFile, "ca-file", "", "PEM CA bundle for a private endpoint")
	f.BoolVar(&c.PathStyle, "path-style", false, "use path-style addressing")
}

// offlineWriter takes the ledger exclusively (the agent must be stopped), without the integrity runtime.
func offlineWriter(ledger string) (*audit.DurableSink, func(), error) {
	if os.Geteuid() != 0 {
		return nil, nil, errors.New("this command must run as root on the host that owns the ledger")
	}
	gate, teardown, err := openAuditFoundation(zap.NewNop(), auditgate.Config{LedgerPath: ledger})
	if err != nil {
		return nil, nil, fmt.Errorf("cannot take the audit ledger (is the agent stopped?): %w", err)
	}
	if m := gate.Mode(); m != auditgate.ModeReadyFoundation {
		teardown()
		return nil, nil, fmt.Errorf("the audit ledger is not healthy (%s); resolve that first", m)
	}
	return gate.Sink(), teardown, nil
}

func newAuditIntegrityCmd() *cobra.Command {
	parent := &cobra.Command{Use: "integrity", Short: "External integrity enforcement for the audit ledger",
		Long: `Signed checkpoints of the audit ledger are published to an external evidence store.
After activation, protected operations are refused unless the evidence is current
within the limits chosen at activation. There is no deactivation, and no command
clears a recorded violation.`}
	var ledger string
	parent.PersistentFlags().StringVar(&ledger, "ledger", "", "audit ledger (default: the agent's)")
	path := func() string {
		if ledger != "" {
			return ledger
		}
		return agent.DurableAuditPath()
	}

	parent.AddCommand(&cobra.Command{
		Use: "keygen", Short: "Create a checkpoint signing key (root)", Args: cobra.NoArgs,
		Long: "Creates a new signing key beside the ledger and prints its public key. Record the public key away from this host. Nothing trusts the key until activation or an acknowledged rotation.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if os.Geteuid() != 0 {
				return errors.New("this command must run as root")
			}
			pub, err := integrity.GenerateKey(path())
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "public key: %x\n", []byte(pub))
			return err
		},
	})

	var (
		req    integrity.ActivationRequest
		keyHex string
	)
	activate := &cobra.Command{
		Use: "activate", Short: "Activate or resume external integrity enforcement (root, agent stopped)", Args: cobra.NoArgs,
		Long: `Requires a healthy schema v2 ledger, a key from "keygen", and a bucket with
versioning and an Object Lock compliance default retention whose writer cannot
delete or change retention. The command checks conditional writes, versioning and
the lock setting. It cannot verify that the store is administered independently:
you declare that with --declare-independent-store.

The state marker moves to format 3, which earlier audit-aware releases refuse.
Releases without any audit marker are not stopped by it. If interrupted, run the
same command again; the installation stays restricted until it completes.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var err error
			if keyHex != "" {
				if req.PublicKey, err = parsePublicKey(keyHex); err != nil {
					return err
				}
			}
			req.LedgerPath = path()
			sink, teardown, err := offlineWriter(req.LedgerPath)
			if err != nil {
				return err
			}
			defer teardown()
			res, err := integrity.Activate(cmd.Context(), sink, req)
			if res.LedgerID != "" {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "ledger id: %s\nactivation id: %s\n", res.LedgerID, res.ActivationID)
			}
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), "Integrity enforcement: ACTIVATED. Record the ledger id and public key away from this host.")
			return err
		},
	}
	backendFlags(activate, &req.Backend)
	activate.Flags().BoolVar(&req.Backend.IndependentAdministration, "declare-independent-store", false, "declare that this host cannot remove or alter stored evidence")
	activate.Flags().StringVar(&keyHex, "public-key", "", "public key printed by keygen")
	activate.Flags().StringVar(&req.Policy, "policy", checkpoint.PolicyStrict, "strict or bounded")
	activate.Flags().Uint64Var(&req.MaxAgeSeconds, "max-age-seconds", 0, "age after which evidence is stale (required)")
	activate.Flags().Uint64Var(&req.MaxRecords, "max-unanchored-records", 0, "records tolerated beyond the last checkpoint (required)")
	parent.AddCommand(activate)

	parent.AddCommand(&cobra.Command{
		Use: "status", Short: "Show this installation's integrity state (read-only)", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			info, err := integrity.Inspect(path())
			if errors.Is(err, integrity.ErrStateMissing) {
				_, err = fmt.Fprintln(cmd.OutOrStdout(), "No integrity state: not activated, or the state is missing (see dso audit status).")
				return err
			}
			if err != nil {
				return err
			}
			enc := json.NewEncoder(cmd.OutOrStdout())
			enc.SetIndent("", "  ")
			return enc.Encode(info)
		},
	})

	var newKey string
	rotate := &cobra.Command{
		Use: "rotate", Short: "Move to a new signing key, authorized by the current one (root, agent stopped)", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			pub, err := parsePublicKey(newKey)
			if err != nil {
				return err
			}
			sink, teardown, err := offlineWriter(path())
			if err != nil {
				return err
			}
			defer teardown()
			rt, err := integrity.Attach(cmd.Context(), sink, path(), nil)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
			defer cancel()
			defer rt.Close(ctx)
			if err := rt.Publisher().RequestRotation(pub); err != nil {
				return err
			}
			if status, err := rt.Publisher().Step(ctx); status != integrity.Healthy {
				return fmt.Errorf("rotation is recorded but not yet effective (%s): %v", status, err)
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), "Signing key rotated. Give the new public key to every independent verifier.")
			return err
		},
	}
	rotate.Flags().StringVar(&newKey, "new-public-key", "", "public key printed by keygen")
	parent.AddCommand(rotate)

	parent.AddCommand(newIntegrityVerifyCmd())
	return parent
}

type ledgerChain []checkpoint.Hash

func (c ledgerChain) Head() uint64 { return uint64(len(c)) }
func (c ledgerChain) HashAt(s uint64) (checkpoint.Hash, bool) {
	if s == 0 || s > uint64(len(c)) {
		return checkpoint.Hash{}, false
	}
	return c[s-1], true
}

func readChain(path string) (ledgerChain, error) {
	records, err := audit.ReadVerified(path)
	if err != nil {
		return nil, err
	}
	var c ledgerChain
	for _, r := range records {
		var h checkpoint.Hash
		if b, err := hex.DecodeString(r.Hash); err != nil || len(b) != len(h) || r.Seq != uint64(len(c))+1 {
			return nil, errors.New("the ledger copy is not a contiguous chain")
		} else {
			copy(h[:], b)
		}
		c = append(c, h)
	}
	return c, nil
}

// trustedState is what the verifier remembers between runs, on its own host.
type trustedState struct {
	LedgerID string `json:"ledger_id"`
	Number   uint64 `json:"number"`
	Digest   string `json:"digest"`
}

func newIntegrityVerifyCmd() *cobra.Command {
	var supplied string
	var (
		backend             evidence.S3Config
		ledgerID, ledger    string
		stateFile           string
		keys, revoked       []string
		maxAge              time.Duration
		asJSON, acceptFirst bool
	)
	cmd := &cobra.Command{
		Use: "verify", Short: "Verify published checkpoints from another machine (read-only for the audited host)", Args: cobra.NoArgs,
		Long: `Runs without the agent. Every trust input is supplied by you and none is read
from the audited installation: the ledger id and public keys recorded at
activation, and --trusted-state, a file this command keeps on the verifier's own
host with the newest checkpoint it has accepted. The first run needs
--accept-first, because there is nothing to compare against yet.

A history too long to list from the start needs --trusted-checkpoint
NUMBER=DIGEST, the "number" and "digest" from another verifier's trusted-state
file. Checkpoints before it are not checked.

Schedule it from your monitoring system and alert on any non-zero status:
  0 ok   20 stale   21 missing   22 conflict   23 rollback   24 invalid
  25 evidence unavailable   1 usage or other failure

Limits: freshness uses the store's timestamps. Without --ledger-copy only the
checkpoints are checked, not the records. Records after the newest checkpoint are
not covered. A holder of a trusted signing key can publish false new history.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			in := checkpoint.Input{Revoked: map[checkpoint.KeyID]uint64{}}
			id, err := hex.DecodeString(ledgerID)
			if err != nil || len(id) != len(in.LedgerID) {
				return errors.New("--ledger-id is 32 hexadecimal characters")
			}
			copy(in.LedgerID[:], id)
			for _, k := range keys {
				pub, err := parsePublicKey(k)
				if err != nil {
					return err
				}
				in.Keys = append(in.Keys, pub)
			}
			if len(in.Keys) == 0 || maxAge <= 0 || stateFile == "" {
				return errors.New("--public-key, --max-age and --trusted-state are required")
			}
			for _, r := range revoked {
				key, last, ok := strings.Cut(r, "=")
				pub, err := parsePublicKey(key)
				n, nerr := strconv.ParseUint(last, 10, 64)
				if !ok || err != nil || nerr != nil {
					return errors.New("--revoked is PUBLICKEY=LAST_GOOD_NUMBER")
				}
				in.Revoked[checkpoint.KeyIDOf(pub)] = n
			}
			var trusted trustedState
			b, err := securefs.ReadPrivateFile(stateFile, 4096)
			switch {
			case errors.Is(err, fs.ErrNotExist) && (acceptFirst || supplied != ""):
			case errors.Is(err, fs.ErrNotExist):
				return errors.New("no trusted state yet: use --accept-first once, on a run you have reason to trust")
			case err != nil:
				return err
			default:
				if json.Unmarshal(b, &trusted) != nil || trusted.LedgerID != ledgerID {
					return errors.New("the trusted state file is unreadable or belongs to another ledger")
				}
				d, derr := hex.DecodeString(trusted.Digest)
				a := &checkpoint.Anchor{Number: trusted.Number}
				if derr != nil || len(d) != len(a.Digest) || trusted.Number == 0 {
					return errors.New("the trusted state file is invalid")
				}
				copy(a.Digest[:], d)
				in.Anchor = a
			}
			if supplied != "" {
				n, digest, ok := strings.Cut(supplied, "=")
				a := &checkpoint.Anchor{}
				d, derr := hex.DecodeString(digest)
				a.Number, err = strconv.ParseUint(n, 10, 64)
				if !ok || err != nil || derr != nil || a.Number == 0 || len(d) != len(a.Digest) {
					return errors.New("--trusted-checkpoint is NUMBER=DIGEST (64 hexadecimal characters)")
				}
				copy(a.Digest[:], d)
				// Trust only moves forward.
				if old := in.Anchor; old != nil && (a.Number < old.Number || a.Number == old.Number && a.Digest != old.Digest) {
					return errors.New("--trusted-checkpoint is behind or differs from the trusted state file")
				}
				in.Anchor = a
			}
			if ledger != "" {
				chain, err := readChain(ledger)
				if err != nil {
					return &exitCodeError{integrityExit[integrity.VerdictInvalid], fmt.Errorf("ledger copy: %w", err)}
				}
				in.Chain = chain
			}
			store, err := evidence.NewS3(backend)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), 2*time.Minute)
			defer cancel()
			report, err := integrity.VerifyStore(ctx, store, in, maxAge, time.Now())
			if err != nil {
				return err
			}
			if report.Verdict == integrity.VerdictOK {
				if err := saveTrusted(ctx, store, in.LedgerID, stateFile, ledgerID, report.Number); err != nil {
					return fmt.Errorf("verified, but the trusted state could not be saved: %w", err)
				}
			}
			if asJSON {
				if err := json.NewEncoder(cmd.OutOrStdout()).Encode(report); err != nil {
					return err
				}
			} else {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "verdict: %s\nlatest checkpoint: %d (record %d)\nledger records compared: %t\n",
					report.Verdict, report.Number, report.Record, report.LedgerChecked)
				if report.Detail != "" {
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "detail: %s\n", printableUntrusted(report.Detail))
				}
			}
			if code, bad := integrityExit[report.Verdict]; bad {
				return &exitCodeError{code, fmt.Errorf("integrity verification: %s", report.Verdict)}
			}
			return nil
		},
	}
	backendFlags(cmd, &backend)
	f := cmd.Flags()
	f.StringVar(&ledgerID, "ledger-id", "", "ledger id recorded at activation")
	f.StringArrayVar(&keys, "public-key", nil, "trusted public key (repeat after rotation)")
	f.StringArrayVar(&revoked, "revoked", nil, "PUBLICKEY=LAST_GOOD_NUMBER for a compromised key")
	f.DurationVar(&maxAge, "max-age", 0, "oldest acceptable newest checkpoint, e.g. 15m")
	f.StringVar(&stateFile, "trusted-state", "", "this verifier's own state file (private)")
	f.StringVar(&supplied, "trusted-checkpoint", "", "NUMBER=DIGEST of a checkpoint you already trust; verification starts there")
	f.StringVar(&ledger, "ledger-copy", "", "a copy of the ledger to compare records")
	f.BoolVar(&acceptFirst, "accept-first", false, "establish trusted state on the first run")
	f.BoolVar(&asJSON, "json", false, "print the report as JSON")
	return cmd
}

func saveTrusted(ctx context.Context, store evidence.Store, ledger [16]byte, path, ledgerID string, number uint64) error {
	data, err := evidence.Find(ctx, store, ledger, number)
	if err != nil {
		return err
	}
	c, err := checkpoint.Parse(data)
	if err != nil {
		return err
	}
	d := c.Digest()
	b, err := json.Marshal(trustedState{ledgerID, number, hex.EncodeToString(d[:])})
	if err != nil {
		return err
	}
	if err := securefs.EnsureDir(filepath.Dir(path)); err != nil {
		return err
	}
	tmp := path + ".new"
	_ = os.Remove(tmp)
	f, err := securefs.CreateExclusive(tmp, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path)) // #nosec G304 -- directory just checked
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}
