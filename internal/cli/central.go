package cli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/docker-secret-operator/dso/internal/audit"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"go.uber.org/zap"
	"golang.org/x/term"

	"github.com/docker-secret-operator/dso/internal/centralsvc"
	"github.com/docker-secret-operator/dso/internal/crypto"
	"github.com/docker-secret-operator/dso/internal/securefs"
	"github.com/docker-secret-operator/dso/internal/setup"
	"github.com/docker-secret-operator/dso/internal/store"
	"github.com/docker-secret-operator/dso/internal/store/sqlite"
)

// `dso central` is the M1 local administration surface of the central secrets
// store. Security assumptions (also in docs/central-store-m1.md):
//
//   - It opens the database file and root key directly, as the invoking OS
//     user. There is no network listener and no authentication or RBAC: whoever
//     can read the key file and database can read every secret. File
//     permissions are the only access control in M1.
//   - Secret values are never accepted as command-line arguments (they would
//     land in shell history and the process list). They come from a hidden
//     terminal prompt or from stdin.
//   - Plaintext is printed only by `secret get --reveal`.
type centralFlags struct {
	db             string
	provider       string
	keyFile        string
	passphraseFile string
	instance       string // a central store configured on the running agent
}

func NewCentralCmd() *cobra.Command {
	f := &centralFlags{}
	cmd := &cobra.Command{
		Use:          "central",
		Short:        "Local administration of the central secrets store (experimental, local-only, no authentication)",
		SilenceUsage: true,
		Long: `Experimental M1 interface to the central secrets store.

This command operates directly on a local SQLite database and root key. It
exposes no network API and performs no authentication or authorization: access
control is the file permissions of the database and key file. Do not use it as
a production secrets workflow yet.`,
	}
	cmd.PersistentFlags().StringVar(&f.db, "db", "", "path to the SQLite database (required)")
	cmd.PersistentFlags().StringVar(&f.provider, "key-provider", "", "root key provider: file or passphrase (required)")
	cmd.PersistentFlags().StringVar(&f.keyFile, "key-file", "", "path to the root key file (required)")
	cmd.PersistentFlags().StringVar(&f.passphraseFile, "passphrase-file", "", "read the passphrase from this file (mode 0600) instead of prompting")

	cmd.PersistentFlags().StringVar(&f.instance, "instance", "", "with a running agent: the central store configured on it (secret get and rollback)")

	cmd.AddCommand(centralInitCmd(f), centralProjectCmd(f), centralEnvCmd(f), centralSecretCmd(f), centralMigrateCmd(f), centralAdoptCmd(f),
		centralBackupCmd(f), centralRestoreCmd(f), centralAuditCmd(f), centralRecoveryStatusCmd(f))
	return cmd
}

func (f *centralFlags) requireCommon() error {
	if f.db == "" || f.keyFile == "" {
		return errors.New("--db and --key-file are required")
	}
	if f.provider != "file" && f.provider != "passphrase" {
		return errors.New("--key-provider must be 'file' or 'passphrase' (there is no default: choose deliberately, see docs/central-store-m1.md)")
	}
	return nil
}

// readPassphraseFile reads a passphrase from a private file. It applies the
// same rules as a key file (securefs): the directory chain must not be
// writable by others, the leaf must not be a symlink, and -- judged on the open
// descriptor, so a swap after the check cannot change what is read -- it must be
// a regular file owned by the current user with no group/other access.
func readPassphraseFile(path string) ([]byte, error) {
	b, err := securefs.ReadPrivateFile(path, 4096)
	if err != nil {
		return nil, fmt.Errorf("passphrase file: %w", err)
	}
	return bytes.TrimRight(b, "\r\n"), nil
}

func promptHidden(cmd *cobra.Command, prompt string) ([]byte, error) {
	fd := int(os.Stdin.Fd()) // #nosec G115 -- stdin fd is small.
	if !term.IsTerminal(fd) {
		return nil, errors.New("no terminal available for a hidden prompt; use --passphrase-file or stdin options")
	}
	_, _ = fmt.Fprint(cmd.ErrOrStderr(), prompt)
	b, err := term.ReadPassword(fd)
	_, _ = fmt.Fprintln(cmd.ErrOrStderr())
	return b, err
}

func (f *centralFlags) passphrase(cmd *cobra.Command, confirm bool) ([]byte, error) {
	if f.passphraseFile != "" {
		return readPassphraseFile(f.passphraseFile)
	}
	p, err := promptHidden(cmd, "Passphrase: ")
	if err != nil {
		return nil, err
	}
	if confirm {
		p2, err := promptHidden(cmd, "Repeat passphrase: ")
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(p, p2) {
			return nil, errors.New("passphrases do not match")
		}
	}
	return p, nil
}

func (f *centralFlags) keyProvider(cmd *cobra.Command) (crypto.KeyProvider, error) {
	switch f.provider {
	case "file":
		return crypto.NewFileKeyProvider(f.keyFile)
	default:
		p, err := f.passphrase(cmd, false)
		if err != nil {
			return nil, err
		}
		defer crypto.Zero(p)
		return crypto.NewPassphraseKeyProvider(f.keyFile, p)
	}
}

// open returns a ready Service and a closer. It never creates, migrates or adopts a store (OD-D50): an older
// schema or a missing binding is refused, unchanged, before it is opened. Missing or invalid key material fails
// before the database is touched.
func (f *centralFlags) open(cmd *cobra.Command) (*centralsvc.Service, func(), error) {
	if err := f.requireCommon(); err != nil {
		return nil, nil, err
	}
	// A mistyped --db must never create a store. Checked BEFORE key-provider construction so a bad path also
	// cannot trigger a passphrase prompt.
	if err := requireExistingDatabase(f.db, "run dso central init first", "symlinks and directories are not accepted"); err != nil {
		return nil, nil, err
	}
	if err := centralsvc.CheckInitialized(f.db); err != nil {
		return nil, nil, err
	}
	if err := centralsvc.CheckSchemaCurrent(f.db); err != nil {
		return nil, nil, err
	}
	kp, err := f.keyProvider(cmd)
	if err != nil {
		return nil, nil, err
	}
	st, err := sqlite.Open(cmd.Context(), f.db, sqlite.Options{NoMigrate: true})
	if err != nil {
		return nil, nil, err
	}
	// A real logger, so a failed best-effort store audit write is visible to the operator.
	svc := centralsvc.New(st, kp, centralAuditLogger())
	svc.NoAdopt, svc.Actor, svc.StoreRef = true, actorName(), centralsvc.PathRef(f.db)
	return svc, func() { _ = st.Close() }, nil
}

// offline admits a command that is not served by the agent (OD-D49): it refuses beside a running agent, never
// falls back after a failure to talk to one, and takes exclusive ownership of the audit ledger.
func (f *centralFlags) offline() (func(), error) {
	client, err := runningAgent()
	if client != nil {
		_ = client.Close()
		return nil, errors.New("this central operation is offline-only: stop the agent, then run it with --db and the key flags")
	}
	if err != nil {
		return nil, err
	}
	if f.instance != "" {
		return nil, errors.New("--instance is only used to read or roll back a secret through a running agent")
	}
	return centralAuthority()
}

// openForWrite is open for a mutating command: offline-only and holding the audit writer.
func (f *centralFlags) openForWrite(cmd *cobra.Command) (*centralsvc.Service, func(), error) {
	release, err := f.offline()
	if err != nil {
		return nil, nil, err
	}
	svc, closeFn, err := f.open(cmd)
	if err != nil {
		release()
		return nil, nil, err
	}
	return svc, func() { closeFn(); release() }, nil
}

// lifecycle runs a store lifecycle command under a durable authorization (OD-D49, OD-D50).
func (f *centralFlags) lifecycle(cmd *cobra.Command, operation string, run func() (string, error)) error {
	release, err := f.offline()
	if err != nil {
		return err
	}
	defer release()
	return centralsvc.AuthorizeLifecycle(cmd.Context(), actorName(), operation, func(context.Context) (string, error) { return run() })
}

// requireExistingDatabase checks, without creating anything, that path names an
// existing regular file. It uses Lstat, so a symlink at the FINAL path
// component is rejected rather than followed; a symlinked parent directory is
// still resolved by the operating system (the store's own directory checks
// apply later), so this is not full path-component symlink protection.
// missingHint and nonRegularHint are the parenthesised advice appended to the
// two refusals, so each caller keeps its own wording.
func requireExistingDatabase(path, missingHint, nonRegularHint string) error {
	fi, err := os.Lstat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("database %s does not exist (%s)", path, missingHint)
	case err != nil:
		return fmt.Errorf("inspecting database %s: %w", path, err)
	case !fi.Mode().IsRegular():
		return fmt.Errorf("database %s is not a regular file (%s)", path, nonRegularHint)
	}
	return nil
}

func actorName() string {
	if u, err := user.Current(); err == nil {
		return "local-cli:" + u.Username
	}
	return "local-cli:unknown"
}

// centralInitAfterKey, when non-nil, runs after the root key is in place and
// before the database is created. Tests use it to simulate a failure at the
// one point that leaves key material without a database.
var centralInitAfterKey func() error

// centralAuditLoggerOverride, when non-nil, replaces the real zap.Logger
// centralAuditLogger would otherwise construct. Tests use it to capture
// init's audit-failure log output deterministically (see
// internal/cli/central_audit_logger_test.go), without constructing a real
// zap.NewProduction logger (which writes to the process's actual stderr)
// on every test run.
var centralAuditLoggerOverride *zap.Logger

// centralAuditLogger returns the logger every `dso central` command uses to
// report best-effort audit-write failures (CLI-logger decision, ratified):
// the same structured logging convention internal/centralsvc's own
// appendAuditBestEffort already uses, not a bespoke stderr format.
// Originally built for `init` alone; (*centralFlags).open and the `init`
// Bind call now share it too, so a best-effort audit-write failure for any
// `dso central` command is observable instead of silently discarded by a
// nil-becomes-zap.NewNop() logger. This changes observability only -- A-2's
// availability-first policy is unchanged; no operation blocks or fails
// because of a logging problem. A minimal zap.NewProduction logger is this
// CLI's own default (no shared `dso`-wide logger construction exists to
// reuse for a short-lived, one-shot command); falling back to zap.NewNop()
// if even that fails is a deliberate choice to never let logger
// construction itself block or fail a command.
func centralAuditLogger() *zap.Logger {
	if centralAuditLoggerOverride != nil {
		return centralAuditLoggerOverride
	}
	// Error level only, not zap.NewProduction's Info+ default: the approved
	// requirement (this file's own earlier test comments) is surfacing
	// best-effort audit-write FAILURES, not routine operational logging
	// (e.g. centralsvc's own s.log.Info("secret read", ...) on every
	// successful reveal). Filtering here keeps that distinction exact now
	// that this logger is shared by every `dso central` command, not just
	// `init` -- a command that only ever logs at error level in the first
	// place, so this is not a behavior change for it.
	cfg := zap.NewProductionConfig()
	cfg.Level = zap.NewAtomicLevelAt(zap.ErrorLevel)
	l, err := cfg.Build()
	if err != nil {
		return zap.NewNop()
	}
	return l
}

func centralInitCmd(f *centralFlags) *cobra.Command {
	var allowColocated, useExistingKey bool
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Create the root key and an empty, key-bound database",
		Long: `Create the root key, an empty database, and bind the database to that key.

Everything that can be checked is checked BEFORE any key material is written
(directory safety, an existing database, an existing key), so the usual
failures leave nothing behind. If the key is installed but the database cannot
be created, the key is kept (it is never deleted or overwritten) and the
database files this run created are removed; fix the cause and re-run with
--use-existing-key to build the database around the key that is already there.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := f.requireCommon(); err != nil {
				return err
			}
			// ---- preflight: no key material is written until all of this passes ----
			dbDir, keyDir := filepath.Dir(f.db), filepath.Dir(f.keyFile)
			for _, d := range []string{dbDir, keyDir} {
				if err := securefs.EnsureDir(d); err != nil {
					return fmt.Errorf("refusing to initialise: %w", err)
				}
			}
			colocated, err := setup.SameDirectory(dbDir, keyDir)
			if err != nil {
				return fmt.Errorf("refusing to initialise: %w", err)
			}
			if colocated && !allowColocated {
				return errors.New("the key file is in the same directory as the database; a copy of that directory (backup, snapshot) would contain both. " +
					"Store the key in a different directory (ideally on separate storage -- DSO cannot verify that), or pass --allow-colocated-key to accept this for testing")
			}
			dbExisted := false
			if fi, err := os.Lstat(f.db); err == nil {
				if fi.Size() > 0 || !fi.Mode().IsRegular() {
					return fmt.Errorf("%s already exists; refusing to initialise over it", f.db)
				}
				dbExisted = true // empty leftover of an earlier failed init; reuse it
			}
			if stale := crypto.StaleTempKeyFiles(keyDir); len(stale) > 0 {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "WARNING: leftover temporary key file(s) from an interrupted installation: %s\n"+
					"They contain key material and are not removed automatically. Delete them yourself once you are sure no database depends on them.\n",
					strings.Join(stale, ", "))
			}
			_, keyErr := os.Lstat(f.keyFile)
			keyExists := keyErr == nil
			if keyExists && !useExistingKey {
				return fmt.Errorf("key file %s already exists and will not be overwritten.\n"+
					"  - If it was left behind by an `init` that failed after installing the key and NO database was created from it, "+
					"re-run with --use-existing-key to build the database around it.\n"+
					"  - If a database already uses it, do not re-initialise: pass the same --db to the other commands.\n"+
					"  - To start over with a new key, move this key file away yourself first", f.keyFile)
			}
			if !keyExists && useExistingKey {
				return fmt.Errorf("--use-existing-key was given but %s does not exist", f.keyFile)
			}

			// ---- key ----
			var kp crypto.KeyProvider
			if keyExists {
				if kp, err = f.keyProvider(cmd); err != nil { // validates it loads, with the passphrase if applicable
					return fmt.Errorf("existing key cannot be used: %w", err)
				}
			} else if f.provider == "file" {
				if _, err = crypto.InstallKeyFile(f.keyFile); err != nil {
					return err
				}
				kp, err = crypto.NewFileKeyProvider(f.keyFile)
			} else {
				p, perr := f.passphrase(cmd, true)
				if perr != nil {
					return perr
				}
				defer crypto.Zero(p)
				if _, err = crypto.InstallPassphraseKeyFile(f.keyFile, p); err != nil {
					return err
				}
				kp, err = crypto.NewPassphraseKeyProvider(f.keyFile, p)
			}
			if err != nil {
				return keptKeyError(f.keyFile, err)
			}

			// ---- database + binding ----
			// recordInitEvent is best-effort (Gate 6, approved: log/report-only,
			// availability-first): a failure to persist this event never changes
			// the result init has already decided. It is only ever called once
			// a *sqlite.Store exists and opened successfully -- a failure before
			// that (preflight, key install, sqlite.Open itself) has no database to
			// write an event into and is therefore, by construction, never
			// recorded; docs/central-store-audit-log.md states this limitation
			// explicitly (F2). Any failure to persist the event itself -- or to
			// even generate its id -- is reported synchronously at error level
			// through the same structured (zap) logging convention the rest of
			// the audit subsystem uses (internal/centralsvc's
			// appendAuditBestEffort), not a bespoke stderr format: F1's
			// remediation found that an earlier version of this fix used plain
			// stderr text, which fixed the "silently discarded" defect but did
			// not satisfy the approved "existing structured logging
			// conventions" requirement. Never a secret value or key material
			// in the logged fields.
			initLogger := centralAuditLogger()
			recordInitEvent := func(st *sqlite.Store, outcome store.AuditOutcome, reason string) {
				if st == nil {
					return
				}
				var idBuf [16]byte
				if _, err := rand.Read(idBuf[:]); err != nil {
					initLogger.Error("init audit event id generation failed",
						zap.String("outcome", string(outcome)), zap.Error(err))
					return
				}
				if _, err := st.AppendAuditEvent(cmd.Context(), store.AuditEvent{
					ID: hex.EncodeToString(idBuf[:]), EventType: store.AuditInit, Outcome: outcome, ReasonCategory: reason,
				}); err != nil {
					initLogger.Error("init audit event persistence failed; command result is unaffected (availability-first policy); "+
						"log-only reporting is not durable or tamper-proof evidence on its own",
						zap.String("outcome", string(outcome)), zap.Error(err))
				}
			}
			fail := func(err error) error {
				if !dbExisted {
					for _, p := range []string{f.db, f.db + "-wal", f.db + "-shm"} {
						_ = os.Remove(p) // only files this run created
					}
				}
				return keptKeyError(f.keyFile, err)
			}
			if centralInitAfterKey != nil {
				if err := centralInitAfterKey(); err != nil {
					return fail(err)
				}
			}
			st, err := sqlite.Open(cmd.Context(), f.db, sqlite.Options{})
			if err != nil {
				return fail(err)
			}
			defer func() { _ = st.Close() }()
			if err := centralsvc.New(st, kp, centralAuditLogger()).Bind(cmd.Context()); err != nil {
				recordInitEvent(st, store.AuditFailure, "db_error")
				_ = st.Close()
				return fail(err)
			}
			recordInitEvent(st, store.AuditSuccess, "")
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Initialised %s, bound to root key id %s (%s provider).\n", f.db, kp.ID(), f.provider)
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Back up the root key separately from the database. Without it the data is unrecoverable.")
			return nil
		},
	}
	cmd.Flags().BoolVar(&allowColocated, "allow-colocated-key", false, "allow the key file in the same directory as the database (testing only)")
	cmd.Flags().BoolVar(&useExistingKey, "use-existing-key", false, "build the database around a key file that already exists (recovery after a failed init); the key is never modified")
	body := cmd.RunE
	cmd.RunE = func(c *cobra.Command, args []string) error {
		if err := f.requireCommon(); err != nil {
			return err
		}
		return f.lifecycle(c, "central:init "+centralsvc.PathRef(f.db)+" key "+centralsvc.PathRef(f.keyFile), func() (string, error) {
			return "", body(c, args)
		})
	}
	return cmd
}

// keptKeyError explains the state after a failure that happened once the key
// existed, so the operator never has to guess whether to delete it.
func keptKeyError(keyFile string, err error) error {
	return fmt.Errorf("%w\n\nThe root key at %s was NOT deleted or changed. No usable database exists yet. "+
		"After fixing the cause, re-run `dso central init ... --use-existing-key` to continue with the same key. "+
		"Do not delete the key unless you are certain no database was ever created with it", err, keyFile)
}

func tabs(cmd *cobra.Command) *tabwriter.Writer {
	return tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
}

// writeCentralJSON writes v to cmd's stdout as exactly one JSON document,
// indented and with non-printable characters escaped exactly like `central
// audit verify --json` already does -- so every `--json` output under
// `central` shares one encoding, and a database-derived value (a slug, a
// name) can never inject terminal control sequences or break the
// single-document-on-stdout contract documented in docs/cli-conventions.md.
// Callers are responsible for never putting a secret value into v.
func writeCentralJSON(cmd *cobra.Command, v any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return err
	}
	_, err := cmd.OutOrStdout().Write(escapeJSONNonPrintable(buf.Bytes()))
	return err
}

// projectJSON is the stable --json document for one project, used by both
// `project list` and `project rename`. CreatedAt is omitted by rename (it
// does not look the row back up) rather than guessed.
type projectJSON struct {
	Slug      string     `json:"slug"`
	Name      string     `json:"name"`
	CreatedAt *time.Time `json:"created_at,omitempty"`
}

// projectRenameJSON is the stable --json document of `project rename`.
type projectRenameJSON struct {
	PreviousSlug string `json:"previous_slug"`
	Slug         string `json:"slug"`
	Name         string `json:"name"`
}

// projectDeleteJSON is the stable --json document of `project delete`. Error
// is populated, and Deleted is false, exactly when the delete was rejected
// (for example a non-empty project); the document is still written to
// stdout in that case, per the documented --json contract.
type projectDeleteJSON struct {
	Slug    string `json:"slug"`
	Deleted bool   `json:"deleted"`
	Error   string `json:"error,omitempty"`
}

func centralProjectCmd(f *centralFlags) *cobra.Command {
	parent := &cobra.Command{Use: "project", Short: "Manage projects"}
	var name string
	create := &cobra.Command{
		Use: "create <slug>", Args: cobra.ExactArgs(1), Short: "Create a project (generates its data key)",
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, closeFn, err := f.openForWrite(cmd)
			if err != nil {
				return err
			}
			defer closeFn()
			p, err := svc.CreateProject(cmd.Context(), args[0], name)
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Created project %s\n", p.Slug)
			return nil
		},
	}
	create.Flags().StringVar(&name, "name", "", "display name")

	var listJSON bool
	list := &cobra.Command{
		Use: "list", Short: "List projects", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			svc, closeFn, err := f.open(cmd)
			if err != nil {
				return err
			}
			defer closeFn()
			ps, err := svc.ListProjects(cmd.Context())
			if err != nil {
				return err
			}
			if listJSON {
				docs := make([]projectJSON, 0, len(ps))
				for _, p := range ps {
					created := p.CreatedAt
					docs = append(docs, projectJSON{Slug: p.Slug, Name: p.Name, CreatedAt: &created})
				}
				return writeCentralJSON(cmd, docs)
			}
			w := tabs(cmd)
			_, _ = fmt.Fprintln(w, "SLUG\tNAME\tCREATED")
			for _, p := range ps {
				_, _ = fmt.Fprintf(w, "%s\t%s\t%s\n", p.Slug, p.Name, p.CreatedAt.Format("2006-01-02 15:04:05Z"))
			}
			return w.Flush()
		},
	}
	list.Flags().BoolVar(&listJSON, "json", false, "print the result as one JSON document")

	var renameName string
	var renameJSON bool
	rename := &cobra.Command{
		Use: "rename <project> <new-slug>", Args: cobra.ExactArgs(2), Short: "Rename a project's slug and/or display name",
		Long: `Renames a project. --name is optional: when it is omitted, the project's
current display name is kept (the underlying store call always sets both
fields together, so the CLI looks the current name up first rather than
risk clearing it).`,
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, closeFn, err := f.openForWrite(cmd)
			if err != nil {
				return err
			}
			defer closeFn()
			newName := renameName
			if !cmd.Flags().Changed("name") {
				ps, err := svc.ListProjects(cmd.Context())
				if err != nil {
					return err
				}
				found := false
				for _, p := range ps {
					if p.Slug == args[0] {
						newName, found = p.Name, true
						break
					}
				}
				if !found {
					return fmt.Errorf("project %s not found", quoteUntrusted(args[0]))
				}
			}
			renameErr := svc.RenameProject(cmd.Context(), args[0], args[1], newName, actorName())
			if renameErr != nil && errors.Is(renameErr, store.ErrConflict) {
				renameErr = fmt.Errorf("slug %s is already in use by another project", quoteUntrusted(args[1]))
			}
			if renameErr != nil {
				return renameErr
			}
			if renameJSON {
				return writeCentralJSON(cmd, projectRenameJSON{PreviousSlug: args[0], Slug: args[1], Name: newName})
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Renamed project %s to %s\n", args[0], args[1])
			return nil
		},
	}
	rename.Flags().StringVar(&renameName, "name", "", "new display name (default: keep the current name)")
	rename.Flags().BoolVar(&renameJSON, "json", false, "print the result as one JSON document")

	var deleteJSON bool
	del := &cobra.Command{
		Use: "delete <project>", Args: cobra.ExactArgs(1), Short: "Delete a project (it must have no environments)",
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, closeFn, err := f.openForWrite(cmd)
			if err != nil {
				return err
			}
			defer closeFn()
			delErr := svc.DeleteProject(cmd.Context(), args[0], actorName())
			if delErr != nil && errors.Is(delErr, store.ErrConflict) {
				delErr = fmt.Errorf("project %s is not empty: delete its environments first", quoteUntrusted(args[0]))
			}
			if deleteJSON {
				doc := projectDeleteJSON{Slug: args[0], Deleted: delErr == nil}
				if delErr != nil {
					doc.Error = printableUntrusted(delErr.Error())
				}
				if err := writeCentralJSON(cmd, doc); err != nil {
					return err
				}
				return delErr
			}
			if delErr != nil {
				return delErr
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Deleted project %s\n", args[0])
			return nil
		},
	}
	del.Flags().BoolVar(&deleteJSON, "json", false, "print the result as one JSON document (also on failure)")

	parent.AddCommand(create, list, rename, del)
	return parent
}

// environmentJSON is the stable --json document for one environment, used by
// `environment list`.
type environmentJSON struct {
	Slug      string    `json:"slug"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
}

// environmentRenameJSON is the stable --json document of `environment rename`.
type environmentRenameJSON struct {
	Project      string `json:"project"`
	PreviousSlug string `json:"previous_slug"`
	Slug         string `json:"slug"`
	Name         string `json:"name"`
}

// environmentDeleteJSON is the stable --json document of `environment
// delete`. Error is populated, and Deleted is false, exactly when the delete
// was rejected (for example a non-empty environment); the document is still
// written to stdout in that case, per the documented --json contract.
type environmentDeleteJSON struct {
	Project string `json:"project"`
	Slug    string `json:"slug"`
	Deleted bool   `json:"deleted"`
	Error   string `json:"error,omitempty"`
}

func centralEnvCmd(f *centralFlags) *cobra.Command {
	parent := &cobra.Command{Use: "environment", Aliases: []string{"environments"}, Short: "Manage environments"}
	var name string
	create := &cobra.Command{
		Use: "create <project> <slug>", Args: cobra.ExactArgs(2), Short: "Create an environment",
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, closeFn, err := f.openForWrite(cmd)
			if err != nil {
				return err
			}
			defer closeFn()
			e, err := svc.CreateEnvironment(cmd.Context(), args[0], args[1], name)
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Created environment %s/%s\n", args[0], e.Slug)
			return nil
		},
	}
	create.Flags().StringVar(&name, "name", "", "display name")

	var listJSON bool
	list := &cobra.Command{
		Use: "list <project>", Args: cobra.ExactArgs(1), Short: "List environments",
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, closeFn, err := f.open(cmd)
			if err != nil {
				return err
			}
			defer closeFn()
			es, err := svc.ListEnvironments(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if listJSON {
				docs := make([]environmentJSON, 0, len(es))
				for _, e := range es {
					docs = append(docs, environmentJSON{Slug: e.Slug, Name: e.Name, CreatedAt: e.CreatedAt})
				}
				return writeCentralJSON(cmd, docs)
			}
			w := tabs(cmd)
			_, _ = fmt.Fprintln(w, "SLUG\tNAME")
			for _, e := range es {
				_, _ = fmt.Fprintf(w, "%s\t%s\n", e.Slug, e.Name)
			}
			return w.Flush()
		},
	}
	list.Flags().BoolVar(&listJSON, "json", false, "print the result as one JSON document")

	var renameName string
	var renameJSON bool
	rename := &cobra.Command{
		Use: "rename <project> <environment> <new-slug>", Args: cobra.ExactArgs(3), Short: "Rename an environment's slug and/or display name",
		Long: `Renames an environment. --name is optional: when it is omitted, the
environment's current display name is kept (the underlying store call always
sets both fields together, so the CLI looks the current name up first rather
than risk clearing it).`,
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, closeFn, err := f.openForWrite(cmd)
			if err != nil {
				return err
			}
			defer closeFn()
			newName := renameName
			if !cmd.Flags().Changed("name") {
				es, err := svc.ListEnvironments(cmd.Context(), args[0])
				if err != nil {
					return err
				}
				found := false
				for _, e := range es {
					if e.Slug == args[1] {
						newName, found = e.Name, true
						break
					}
				}
				if !found {
					return fmt.Errorf("environment %s/%s not found", quoteUntrusted(args[0]), quoteUntrusted(args[1]))
				}
			}
			renameErr := svc.RenameEnvironment(cmd.Context(), args[0], args[1], args[2], newName, actorName())
			if renameErr != nil && errors.Is(renameErr, store.ErrConflict) {
				renameErr = fmt.Errorf("slug %s is already in use by another environment in project %s", quoteUntrusted(args[2]), quoteUntrusted(args[0]))
			}
			if renameErr != nil {
				return renameErr
			}
			if renameJSON {
				return writeCentralJSON(cmd, environmentRenameJSON{Project: args[0], PreviousSlug: args[1], Slug: args[2], Name: newName})
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Renamed environment %s/%s to %s\n", args[0], args[1], args[2])
			return nil
		},
	}
	rename.Flags().StringVar(&renameName, "name", "", "new display name (default: keep the current name)")
	rename.Flags().BoolVar(&renameJSON, "json", false, "print the result as one JSON document")

	var deleteJSON bool
	del := &cobra.Command{
		Use: "delete <project> <environment>", Args: cobra.ExactArgs(2), Short: "Delete an environment (it must have no secrets)",
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, closeFn, err := f.openForWrite(cmd)
			if err != nil {
				return err
			}
			defer closeFn()
			delErr := svc.DeleteEnvironment(cmd.Context(), args[0], args[1], actorName())
			if delErr != nil && errors.Is(delErr, store.ErrConflict) {
				delErr = fmt.Errorf("environment %s is not empty: delete its secrets first", quoteUntrusted(args[1]))
			}
			if deleteJSON {
				doc := environmentDeleteJSON{Project: args[0], Slug: args[1], Deleted: delErr == nil}
				if delErr != nil {
					doc.Error = printableUntrusted(delErr.Error())
				}
				if err := writeCentralJSON(cmd, doc); err != nil {
					return err
				}
				return delErr
			}
			if delErr != nil {
				return delErr
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Deleted environment %s/%s\n", args[0], args[1])
			return nil
		},
	}
	del.Flags().BoolVar(&deleteJSON, "json", false, "print the result as one JSON document (also on failure)")

	parent.AddCommand(create, list, rename, del)
	return parent
}

// readValue obtains a secret value without ever taking it from argv.
func readValue(cmd *cobra.Command, fromStdin bool) ([]byte, error) {
	if fromStdin {
		b, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), crypto.MaxPlaintextSize+1))
		if err != nil {
			return nil, err
		}
		// A single trailing newline from `echo`/heredocs is not part of the value.
		b = bytes.TrimSuffix(b, []byte("\n"))
		return b, nil
	}
	b, err := promptHidden(cmd, "Value: ")
	if err != nil {
		return nil, fmt.Errorf("%w (or pass --value-stdin)", err)
	}
	return b, nil
}

// secretMetaJSON is the stable --json document for one entry of `secret
// list`. It never carries a value, by construction: store.SecretMeta itself
// has no value field.
type secretMetaJSON struct {
	Name                  string    `json:"name"`
	LatestVersion         int       `json:"latest_version"`
	LatestVersionDisabled bool      `json:"latest_version_disabled"`
	VersionCount          int       `json:"version_count"`
	CreatedBy             string    `json:"created_by"`
	CreatedAt             time.Time `json:"created_at"`
}

// versionMetaJSON is the stable --json document for one entry of `secret
// versions`. It never carries a value, by construction: store.VersionMeta
// itself has no value field.
type versionMetaJSON struct {
	Version   int       `json:"version"`
	CreatedBy string    `json:"created_by"`
	CreatedAt time.Time `json:"created_at"`
	Disabled  bool      `json:"disabled"`
	Comment   string    `json:"comment,omitempty"`
}

// secretRollbackJSON is the stable --json document of `secret rollback`. It
// never carries a value: rollback copies ciphertext inside the service and
// the CLI only ever sees version numbers.
type secretRollbackJSON struct {
	Project     string `json:"project"`
	Environment string `json:"environment"`
	Name        string `json:"name"`
	FromVersion int    `json:"from_version"`
	NewVersion  int    `json:"new_version"`
}

func centralSecretCmd(f *centralFlags) *cobra.Command {
	parent := &cobra.Command{Use: "secret", Short: "Manage versioned secrets"}

	var comment string
	var stdin bool
	valueCmd := func(use, short string, add bool) *cobra.Command {
		c := &cobra.Command{
			Use: use + " <project> <environment> <name>", Args: cobra.ExactArgs(3), Short: short,
			RunE: func(cmd *cobra.Command, args []string) error {
				svc, closeFn, err := f.openForWrite(cmd)
				if err != nil {
					return err
				}
				defer closeFn()
				v, err := readValue(cmd, stdin)
				if err != nil {
					return err
				}
				defer crypto.Zero(v)
				if add {
					n, err := svc.AddVersion(cmd.Context(), args[0], args[1], args[2], v, actorName(), comment)
					if err != nil {
						return err
					}
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Created version %d of %s\n", n, args[2])
					return nil
				}
				if err := svc.CreateSecret(cmd.Context(), args[0], args[1], args[2], v, actorName(), comment); err != nil {
					return err
				}
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Created secret %s (version 1)\n", args[2])
				return nil
			},
		}
		c.Flags().BoolVar(&stdin, "value-stdin", false, "read the value from stdin instead of a hidden prompt")
		c.Flags().StringVar(&comment, "comment", "", "free-text note stored with the version (not secret)")
		return c
	}

	var version int
	var reveal bool
	get := &cobra.Command{
		Use: "get <project> <environment> <name>", Args: cobra.ExactArgs(3),
		Short: "Print a secret value (requires --reveal)",
		RunE: func(cmd *cobra.Command, args []string) error {
			if !reveal {
				return errors.New("refusing to print a secret value without --reveal")
			}
			if done, err := f.mediatedGet(cmd, args, version); done {
				return err
			}
			release, err := centralAuthority()
			if err != nil {
				return err
			}
			defer release()
			svc, closeFn, err := f.open(cmd)
			if err != nil {
				return err
			}
			defer closeFn()
			v, err := svc.GetValue(cmd.Context(), args[0], args[1], args[2], version)
			if err != nil {
				return err
			}
			defer v.Zero()
			_, err = cmd.OutOrStdout().Write(v.Plaintext)
			if err == nil && term.IsTerminal(int(os.Stdout.Fd())) { // #nosec G115 -- a terminal file descriptor is a small non-negative OS value
				_, _ = fmt.Fprintln(cmd.OutOrStdout())
			}
			return err
		},
	}
	get.Flags().IntVar(&version, "version", 0, "version number (default: the newest version; fails if it is disabled)")
	get.Flags().BoolVar(&reveal, "reveal", false, "print the plaintext value")

	var listJSON bool
	list := &cobra.Command{
		Use: "list <project> <environment>", Args: cobra.ExactArgs(2), Short: "List secret names and metadata (no values)",
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, closeFn, err := f.open(cmd)
			if err != nil {
				return err
			}
			defer closeFn()
			ms, err := svc.ListSecrets(cmd.Context(), args[0], args[1])
			if err != nil {
				return err
			}
			if listJSON {
				docs := make([]secretMetaJSON, 0, len(ms))
				for _, m := range ms {
					docs = append(docs, secretMetaJSON{
						Name: m.Name, LatestVersion: m.LatestVersion, LatestVersionDisabled: m.LatestVersionDisabled,
						VersionCount: m.VersionCount, CreatedBy: m.CreatedBy, CreatedAt: m.CreatedAt,
					})
				}
				return writeCentralJSON(cmd, docs)
			}
			w := tabs(cmd)
			_, _ = fmt.Fprintln(w, "NAME\tLATEST\tVERSIONS\tCREATED BY\tCREATED")
			for _, m := range ms {
				latest := fmt.Sprint(m.LatestVersion)
				if m.LatestVersionDisabled {
					latest += " (DISABLED)"
				}
				_, _ = fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\n", m.Name, latest, m.VersionCount, m.CreatedBy, m.CreatedAt.Format("2006-01-02 15:04:05Z"))
			}
			return w.Flush()
		},
	}
	list.Flags().BoolVar(&listJSON, "json", false, "print the result as one JSON document (never includes a value)")

	var versionsJSON bool
	versions := &cobra.Command{
		Use: "versions <project> <environment> <name>", Args: cobra.ExactArgs(3), Short: "List version metadata (no values)",
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, closeFn, err := f.open(cmd)
			if err != nil {
				return err
			}
			defer closeFn()
			vs, err := svc.ListVersions(cmd.Context(), args[0], args[1], args[2])
			if err != nil {
				return err
			}
			if versionsJSON {
				docs := make([]versionMetaJSON, 0, len(vs))
				for _, v := range vs {
					docs = append(docs, versionMetaJSON{
						Version: v.Version, CreatedBy: v.CreatedBy, CreatedAt: v.CreatedAt,
						Disabled: v.DisabledAt != nil, Comment: v.Comment,
					})
				}
				return writeCentralJSON(cmd, docs)
			}
			w := tabs(cmd)
			_, _ = fmt.Fprintln(w, "VERSION\tCREATED BY\tCREATED\tSTATE\tCOMMENT")
			for _, v := range vs {
				state := "enabled"
				if v.DisabledAt != nil {
					state = "disabled"
				}
				_, _ = fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\n", v.Version, v.CreatedBy, v.CreatedAt.Format("2006-01-02 15:04:05Z"), state, v.Comment)
			}
			return w.Flush()
		},
	}
	versions.Flags().BoolVar(&versionsJSON, "json", false, "print the result as one JSON document (never includes a value)")

	disable := &cobra.Command{
		Use: "disable-version <project> <environment> <name> <version>", Args: cobra.ExactArgs(4), Short: "Disable a version (kept, but no longer readable)",
		RunE: func(cmd *cobra.Command, args []string) error {
			n, err := strconv.Atoi(args[3])
			if err != nil || n < 1 {
				return errors.New("version must be a positive integer")
			}
			svc, closeFn, err := f.openForWrite(cmd)
			if err != nil {
				return err
			}
			defer closeFn()
			if err := svc.DisableVersion(cmd.Context(), args[0], args[1], args[2], n, actorName()); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Disabled version %d of %s\n", n, args[2])
			return nil
		},
	}

	var rollbackComment string
	var rollbackJSON bool
	rollback := &cobra.Command{
		Use: "rollback <project> <environment> <name> <version>", Args: cobra.ExactArgs(4),
		Short: "Create a new version whose value equals an older version's (never an in-place revert)",
		RunE: func(cmd *cobra.Command, args []string) error {
			n, err := strconv.Atoi(args[3])
			if err != nil || n < 1 {
				return errors.New("version must be a positive integer")
			}
			if done, err := f.mediatedRollback(cmd, args, n, rollbackComment, rollbackJSON); done {
				return err
			}
			release, err := centralAuthority()
			if err != nil {
				return err
			}
			defer release()
			svc, closeFn, err := f.open(cmd)
			if err != nil {
				return err
			}
			defer closeFn()
			newVersion, err := svc.RollbackSecret(cmd.Context(), args[0], args[1], args[2], n, actorName(), rollbackComment)
			if err != nil {
				return err
			}
			if rollbackJSON {
				return writeCentralJSON(cmd, secretRollbackJSON{
					Project: args[0], Environment: args[1], Name: args[2], FromVersion: n, NewVersion: newVersion,
				})
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Rolled back %s to version %d (created version %d)\n", args[2], n, newVersion)
			return nil
		},
	}
	rollback.Flags().StringVar(&rollbackComment, "comment", "", "free-text note stored with the new version (not secret)")
	rollback.Flags().BoolVar(&rollbackJSON, "json", false, "print the result as one JSON document (never includes a value)")

	del := &cobra.Command{
		Use: "delete <project> <environment> <name>", Args: cobra.ExactArgs(3), Short: "Soft-delete a secret (versions retained)",
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, closeFn, err := f.openForWrite(cmd)
			if err != nil {
				return err
			}
			defer closeFn()
			if err := svc.DeleteSecret(cmd.Context(), args[0], args[1], args[2], actorName()); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Deleted secret %s\n", args[2])
			return nil
		},
	}

	parent.AddCommand(valueCmd("create", "Create a secret (value from a hidden prompt or stdin)", false),
		valueCmd("add-version", "Add a new immutable version (value from a hidden prompt or stdin)", true),
		get, list, versions, disable, rollback, del)
	return parent
}

// centralBackupCmd adds `dso central backup` (Phase 2 Step 5.4, approved
// design/decision-resolution). It requires only --db: backup never needs or
// touches key material, since it copies ciphertext and wrapped keys as-is
// without decrypting anything.
func centralBackupCmd(f *centralFlags) *cobra.Command {
	var out string
	cmd := &cobra.Command{
		Use:   "backup",
		Short: "Write a verified, on-demand snapshot of the central database",
		Long: `Writes a complete, self-contained, independently verified snapshot of
the central database to --out, using the same consistency mechanism (SQLite's
own VACUUM INTO) and verification (PRAGMA integrity_check plus a schema
version check) as the existing migration-time backup. It never overwrites an
existing file at --out.

The backup contains every table, including the full audit history. It never
contains the root key or passphrase: preserve that separately, or this backup
cannot be used to recover any secret value. Backups are never pruned
automatically; managing accumulated backup files is the operator's
responsibility.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if f.db == "" {
				return errors.New("--db is required")
			}
			if out == "" {
				return errors.New("--out is required")
			}
			// sqlite.Open creates a missing database (and its directory and
			// lock sidecar), which would turn a mistyped --db into an empty
			// database and a "successful" backup of nothing. Require an
			// existing regular file BEFORE anything is opened or created.
			// Lstat, so a symlink is reported as such rather than followed.
			if err := requireExistingDatabase(f.db, "backup does not create one",
				"backup does not follow symlinks or open directories"); err != nil {
				return err
			}
			// An existing file is not necessarily an initialized database, and
			// sqlite.Open would migrate a zero-byte or foreign file, Backup would
			// append an audit event to whatever it opened, and closing it would
			// checkpoint away the WAL of an interrupted init. Every state that is
			// not an initialized (or adoptable) database is refused before anything
			// is opened or created, including a corrupt binding: backing it up would
			// append an audit event to the corrupt file. The error is returned
			// unchanged. To preserve a suspect database, copy its files by hand.
			if err := centralsvc.CheckInitialized(f.db); err != nil {
				return err
			}
			// KeepSchema: an older store is backed up as it is, without being migrated or adopted. The
			// authorization and outcome are in the DSO audit ledger; nothing is written to the source.
			st, err := sqlite.Open(cmd.Context(), f.db, sqlite.Options{KeepSchema: true})
			if err != nil {
				return err
			}
			defer func() { _ = st.Close() }()
			path, err := centralBackup(cmd.Context(), st, out)
			var syncErr *sqlite.BackupDirectorySyncError
			if errors.As(err, &syncErr) {
				// The backup is written and verified; only its directory entry's durability is unconfirmed.
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %v\n", syncErr)
			} else if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Backup written to %s\n", path)
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Reminder: this backup does not include the root key or passphrase; preserve that material separately.")
			return nil
		},
	}
	cmd.Flags().StringVar(&out, "out", "", "destination path for the backup (required; must not already exist)")
	body := cmd.RunE
	cmd.RunE = func(c *cobra.Command, args []string) error {
		if f.db == "" || out == "" {
			return body(c, args) // reports the missing flag; nothing is opened
		}
		return f.lifecycle(c, "central:backup "+centralsvc.PathRef(f.db)+" to "+centralsvc.PathRef(out), func() (string, error) {
			return "", body(c, args)
		})
	}
	return cmd
}

// centralRecoveryStatusCmd adds `dso central recovery-status` (Phase D): a
// read-only report of recovery-related artifacts left beside --db by a raw
// preservation or a Restore displacement (see docs/central-store-crash-
// recovery.md). It never opens the active database through SQLite, never
// triggers WAL recovery, never creates or modifies a -wal/-shm/-journal
// sidecar, and never deletes, renames, repairs or otherwise acts on anything
// it finds. It is strictly detection, observation, classification and
// reporting -- recovery and cleanup are out of scope and not implemented
// here or anywhere else in this phase.
func centralRecoveryStatusCmd(f *centralFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "recovery-status",
		Short: "Report recovery-related artifacts left beside the database, without changing anything",
		Long: `Looks beside --db for the on-disk leftovers a raw preservation or a Restore
displacement can leave: a raw preservation directory ("<db>.pre-restore-raw-*",
published or still ".partial"), a displacement aside directory
("<db>.replaced-*"), and a prepared-replacement temporary file
("<db>.restoring-*"). It reports, for each one, the filesystem facts the
scanner can prove and the specific questions it cannot answer -- it never
claims an artifact is safe to delete or safe to restore, never infers what
happened from a filename, timestamp or directory shape alone, and never
treats age alone as proof of anything.

This command does not require --db to exist: a crash can leave the active
database missing entirely, which is one of the states worth reporting.

Before reading the filesystem it attempts the shared central lock, the same
one every other dso central command takes. This advisory lock coordinates
dso central processes only -- it does not exclude an external SQLite process
or another host. If acquisition succeeds, it scans and reports the recovery
artifacts it finds. If acquisition fails (for example because an exclusive
Restore is in progress), scanning and classification are NOT performed: no
filesystem fact is read or reported for that run, and the result is
explicitly inconclusive. Retry once the competing dso central operation has
released the lock.

This command never performs recovery or cleanup: it does not delete, rename,
move, repair or install anything, and it appends no audit event.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if f.db == "" {
				return errors.New("--db is required")
			}
			res, err := centralsvc.ScanActiveRecoveryArtifacts(f.db, 0)
			if err != nil {
				return err
			}
			printRecoveryScanResult(cmd, res)
			return nil
		},
	}
	return cmd
}

func printRecoveryScanResult(cmd *cobra.Command, res centralsvc.RecoveryScanResult) {
	out := cmd.OutOrStdout()
	_, _ = fmt.Fprintf(out, "Recovery artifact scan for %s\n", res.DBPath)
	_, _ = fmt.Fprintf(out, "Shared central lock acquired: %t\n", res.LockAcquired)
	_, _ = fmt.Fprintf(out, "  %s\n", res.LockNote)
	_, _ = fmt.Fprintln(out, "This scan does not perform recovery or cleanup: nothing was deleted, renamed, repaired or installed.")
	if !res.Scanned {
		_, _ = fmt.Fprintln(out, "Artifact scanning and classification were NOT performed, because the shared lock could not be acquired.")
		_, _ = fmt.Fprintln(out, "Whether recovery artifacts exist beside this path is UNKNOWN from this run. Retry once the conflicting dso central process has finished.")
		return
	}
	if len(res.Artifacts) == 0 {
		_, _ = fmt.Fprintln(out, "No recovery artifacts were found beside this path.")
		return
	}
	for i, a := range res.Artifacts {
		_, _ = fmt.Fprintf(out, "\n[%d] %s\n", i+1, a.Path)
		_, _ = fmt.Fprintf(out, "    Kind:       %s\n", a.Kind)
		_, _ = fmt.Fprintf(out, "    Confidence: %s\n", a.Confidence)
		if a.MainDatabaseUnsafe {
			_, _ = fmt.Fprintln(out, "    The active database must NOT be treated as safe to open based on this artifact's state.")
		}
		_, _ = fmt.Fprintln(out, "    Facts:")
		for _, fct := range a.Facts {
			_, _ = fmt.Fprintf(out, "      - %s\n", fct)
		}
		if len(a.Unresolved) > 0 {
			_, _ = fmt.Fprintln(out, "    Unresolved (manual judgment required):")
			for _, u := range a.Unresolved {
				_, _ = fmt.Fprintf(out, "      - %s\n", u)
			}
		}
	}
}

// printCandidateInfo shows a restore candidate's path and its validated,
// non-sensitive metadata -- schema version and its own audit-chain tip,
// where available -- so an operator has the information the approved design
// calls for before confirming a destructive restore (audit finding F8: the
// candidate's own path/filename is included, not just its contents, since
// the operator may be comparing this output against a log or a script's own
// record of which file it asked for).
func printCandidateInfo(cmd *cobra.Command, candidatePath string, info sqlite.CandidateInfo) {
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Candidate: %s\n", candidatePath)
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Candidate schema version: %d\n", info.SchemaVersion)
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Candidate audit events:   %d\n", info.EventCount)
	if info.LastEvent != nil {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Candidate audit-chain tip: %s (%s, %s)\n",
			info.LastEvent.ID, info.LastEvent.EventType, info.LastEvent.CreatedAt.UTC().Format(time.RFC3339))
	} else {
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Candidate audit chain: empty")
	}
}

type centralBackupFunc func(context.Context, *sqlite.Store, string) (string, error)

// centralBackup is a variable so tests can inject a directory-sync warning.
var centralBackup centralBackupFunc = func(ctx context.Context, st *sqlite.Store, out string) (string, error) {
	return st.Backup(ctx, out)
}

// centralRestoreCmd adds `dso central restore` (Phase 2 Step 5.4, approved
// design/decision-resolution).
//
// Known, explicitly disclosed limitations (historical design references,
// NOT present in this checkout or its git history, so unverifiable here:
// docs/reviews/2026-10-25-central-store-phase2-backup-restore-design.md and
// docs/reviews/2026-10-29-central-store-phase2-backup-restore-decision-resolution.md):
//   - audit-chain verification proves the candidate's own internal
//     consistency, not that it is the newest legitimate state; restoring an
//     older valid backup over a database with more recent activity is NOT
//     detected by this command.
//   - successful validation proves SQLite structural integrity and that the
//     configured root key matches the candidate's binding; it does NOT
//     prove every secret version's ciphertext is decryptable.
//   - this command has no caller-specific authorization: anyone able to run
//     `dso central` as the owning OS user can run it, identically to every
//     other `dso central` command today.
func centralRestoreCmd(f *centralFlags) *cobra.Command {
	var from string
	var dryRun, force bool
	var cancelled, replaceUnrelated bool
	cmd := &cobra.Command{
		Use:   "restore",
		Short: "Validate, and optionally perform, a restore of the central database from a backup",
		Long: `Validates a backup candidate (SQLite integrity, schema compatibility, full
audit-chain self-consistency, and root-key binding) and, unless --dry-run is
given, replaces the active database with it after creating and verifying a
mandatory safety snapshot of the active database and obtaining explicit
confirmation.

Known limitations:
  - audit-chain verification cannot detect that an older, internally valid
    backup is being restored over a database with more recent activity.
  - successful validation does not prove every secret version's ciphertext
    in the candidate is decryptable; it proves SQLite structural integrity
    and that the configured root key matches the candidate's binding.
  - authorization is a durable record in the DSO audit ledger, not a
    per-user permission: anyone able to run 'dso central' as the user owning
    the ledger and store can run it.
  - restoring an older backup migrates it to the current schema as part of the
    restore.
  - an active database bound to a different root key is not replaced unless
    --replace-unrelated is given.

Restore is an OFFLINE operator action. It takes an exclusive cross-process
lock on the active database for the duration of the restore (see
docs/security/restore-concurrency-design.md): any other 'dso central'
command running against the same database will fail with a clear
"database is locked" error rather than racing restore's replacement of the
file. Stop every other process that uses the active database before
restoring anyway -- the lock prevents data loss from a concurrent 'dso
central' invocation, but offers no protection against a process outside
this codebase (e.g. a script opening the database file directly).

--dry-run performs every validation check and reports the result without
touching the active database, creating a safety snapshot, recording a
restore event, or taking the exclusive lock.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := f.requireCommon(); err != nil {
				return err
			}
			if from == "" {
				return errors.New("--from is required")
			}
			kp, err := f.keyProvider(cmd)
			if err != nil {
				return err
			}
			stopCleanup := sqlite.InstallStagingSignalCleanup()
			defer stopCleanup()
			// One buffered reader for both prompts: a second one would lose piped input.
			in := bufio.NewReader(cmd.InOrStdin())
			result, err := centralsvc.Restore(cmd.Context(), centralsvc.RestoreOptions{
				CandidatePath: from,
				DBPath:        f.db,

				RefuseUnrelatedActive: !replaceUnrelated,

				KeyProvider: kp,
				DryRun:      dryRun,
				Actor:       actorName(),
				Logger:      centralAuditLogger(),
				Confirm: func(info sqlite.CandidateInfo) bool {
					printCandidateInfo(cmd, from, info)
					if force {
						return true
					}
					return promptApprovalIO(in, cmd.OutOrStdout(), fmt.Sprintf(
						"This will replace the active database at %s. A safety snapshot will be kept. "+
							"Restore is offline and holds an exclusive lock for its duration, so a concurrent "+
							"'dso central' command will fail rather than race it -- stop every other process "+
							"using this database anyway, since a tool outside dso is not covered by that lock "+
							"and its writes can still be lost. Continue?", f.db))
				},
				// Never answered by --force: the core requires an explicit second yes.
				ConfirmAfterPreservation: func(plan centralsvc.RestorePlan, p centralsvc.PreservationInfo) bool {
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "The active database cannot be trusted and will be replaced without being opened:\n  - %s\nRaw preservation: %s\n",
						strings.Join(plan.PreserveReasons, "\n  - "), p.Dir)
					return promptApprovalIO(in, cmd.OutOrStdout(), "Replace it? (--force does not answer this prompt)")
				},
			})
			if errors.Is(err, centralsvc.ErrRestoreNotConfirmed) {
				cancelled = true
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Restore cancelled.")
				return nil
			}
			if errors.Is(err, centralsvc.ErrRestoreSecondConfirmationDeclined) {
				cancelled = true
			}
			if err != nil {
				return err
			}
			if dryRun {
				printCandidateInfo(cmd, from, result.CandidateInfo)
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Dry run: candidate passed validation. The active database was not modified.")
				return nil
			}
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Restore complete.")
			for _, kept := range []struct{ label, path string }{
				{"Safety snapshot", result.SafetySnapshot},
				{"Raw preservation", result.RawPreservation},
				{"Original files moved to", result.DisplacedDir},
			} {
				if kept.path != "" {
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s: %s\n", kept.label, kept.path)
				}
			}
			if result.RestoreEventID != "" {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Restore audit event: %s\n", result.RestoreEventID)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&from, "from", "", "path to the backup to restore from (required)")
	cmd.Flags().BoolVar(&replaceUnrelated, "replace-unrelated", false, "allow replacing an active database that is bound to a different root key")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "validate the candidate and report the result without modifying the active database")
	cmd.Flags().BoolVar(&force, "force", false, "skip the first confirmation prompt (the second one, asked for an untrusted active database, is never skipped)")
	body := cmd.RunE
	cmd.RunE = func(c *cobra.Command, args []string) error {
		cancelled = false
		if dryRun || from == "" || f.db == "" {
			return body(c, args) // validation only: the active database is not touched
		}
		return f.lifecycle(c, "central:restore "+centralsvc.PathRef(f.db)+" from "+centralsvc.PathRef(from), func() (string, error) {
			err := body(c, args)
			if cancelled {
				return audit.SecretCancelled, err
			}
			return "", err
		})
	}
	return cmd
}

// promptApprovalIO asks prompt on out and reads one line from in; only an
// explicit "y"/"yes" (case-insensitive) approves. EOF or any other answer
// declines. It uses the command's own streams, unlike promptForApproval
// (which is bound to the process's os.Stdin/os.Stdout), so the restore
// confirmation can be driven and captured through the Cobra command.
func promptApprovalIO(in io.Reader, out io.Writer, prompt string) bool {
	_, _ = fmt.Fprintf(out, "%s [y/N] ", prompt)
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && line == "" {
		return false
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes"
}

// auditVerifyJSON is the stable --json document of `audit verify`. Optional
// fields are omitted when they do not apply; nothing is guessed.
type auditVerifyJSON struct {
	Status         string `json:"status"` // verified | integrity_failure | unavailable
	EventCount     *int   `json:"event_count,omitempty"`
	TipEventID     string `json:"tip_event_id,omitempty"`
	FailureIndex   *int   `json:"failure_index,omitempty"`
	FailureEventID string `json:"failure_event_id,omitempty"`
	FailureReason  string `json:"failure_reason,omitempty"`
	Error          string `json:"error,omitempty"`
}

func centralAuditCmd(f *centralFlags) *cobra.Command {
	parent := &cobra.Command{Use: "audit", Short: "Inspect the audit log"}
	var asJSON bool
	verify := &cobra.Command{
		Use:   "verify",
		Short: "Verify the integrity of the audit hash chain (read-only)",
		Args:  cobra.NoArgs,
		Long: `Recomputes the audit log's SHA-256 hash chain and reports whether it is
internally consistent. It is strictly read-only: it needs no key, appends no
audit event, runs no migration and creates nothing. The database file is never
opened by SQLite; a private temporary copy of it (and of any -wal/-shm files)
is verified instead, so the original and its sidecars are not touched. The copy
needs temporary disk space about the size of the database and is removed when
the command finishes or is interrupted by SIGINT/SIGTERM. After SIGKILL or a
machine failure it cannot be removed automatically: a directory named
dso-restore-validate-* (mode 0700) can remain in the temporary directory and
should be deleted manually. A -wal or -shm file that is a symbolic link or not
a regular file makes verification unavailable.

An empty audit log (zero events) is reported as verified.

Exit status:
  0   verified
  1   usage error, or any other command failure
  10  integrity failure: a hash or link in the chain does not match
  11  verification unavailable: the database could not be verified (for
      example unreadable, unsafe, no audit log, unsupported schema); this is
      not evidence of tampering
Codes 10 and 11 apply only to this command. Scripts should treat any non-zero
exit status as failure.

--json prints exactly one document on stdout, also on failure:
  status            "verified", "integrity_failure" or "unavailable"
  event_count       number of events read (omitted when unavailable)
  tip_event_id      id of the last event (verified, non-empty chain only)
  failure_index     0-based position of the first failing event
  failure_event_id  id of the first failing event
  failure_reason    why it failed
  error             sanitized reason verification was unavailable (no paths;
                    details are written to stderr only)

Same-user access. The database is safety-checked and then copied by path, and
its -wal/-shm files are checked only for being regular files (not symbolic
links), not for owner or mode. A process running as the same operating-system
user with write access to the database directory can still race these checks;
they do not defend against that.

Concurrent changes. The verified copy is made with plain file reads, not a
transactionally consistent snapshot. If the database or its -wal file changes
while it is being copied, the copy is retried; if no stable copy can be
obtained the result is exit 11 (verification unavailable), which means the
check could not be done and is not evidence of tampering. Verify while no
process is writing to the database for the most reliable result.

Limitations. The chain is unkeyed: anyone who can modify the database can
recompute it, so a "verified" result does NOT prove authenticity. It also
cannot detect deletion of the newest events or replacement of the database by
an older, internally valid copy. This command is not authentication or
authorization, and not a tamper-proof guarantee.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if f.db == "" {
				return errors.New("--db is required")
			}
			stopCleanup := sqlite.InstallStagingSignalCleanup()
			defer stopCleanup()
			res := sqlite.VerifyAuditLog(cmd.Context(), f.db)
			doc := auditVerifyJSON{Status: string(res.Status)}
			var failure error
			switch res.Status {
			case sqlite.AuditVerified:
				n := res.EventCount
				doc.EventCount, doc.TipEventID = &n, res.TipEventID
			case sqlite.AuditIntegrityFailure:
				n, i := res.EventCount, res.FailureIndex
				doc.EventCount, doc.FailureIndex = &n, &i
				doc.FailureEventID, doc.FailureReason = res.FailureEventID, res.FailureReason
				failure = &exitCodeError{exitAuditIntegrityFailure, fmt.Errorf(
					"audit chain integrity failure at index %d (event %s): %s", res.FailureIndex, quoteUntrusted(res.FailureEventID), printableUntrusted(res.FailureReason))}
			default:
				// Structured output carries only the sanitized reason; the
				// underlying detail (which can contain paths) goes to stderr only.
				doc.Error = res.Reason
				failure = &exitCodeError{exitAuditUnavailable, fmt.Errorf("audit chain verification unavailable: %s (detail: %s)", printableUntrusted(res.Reason), printableUntrusted(res.Err.Error()))}
			}
			out := cmd.OutOrStdout()
			if asJSON {
				if err := writeCentralJSON(cmd, doc); err != nil {
					return err
				}
				return failure
			}
			switch res.Status {
			case sqlite.AuditVerified:
				_, _ = fmt.Fprintf(out, "Audit chain: VERIFIED (%d events)\n", res.EventCount)
				if res.TipEventID != "" {
					_, _ = fmt.Fprintf(out, "Tip event: %s\n", quoteUntrusted(res.TipEventID))
				}
				_, _ = fmt.Fprintln(out, "Note: the chain is unkeyed. This does not prove authenticity, and cannot detect deleted newest events or rollback to an older valid copy.")
			case sqlite.AuditIntegrityFailure:
				_, _ = fmt.Fprintf(out, "Audit chain: INTEGRITY FAILURE at index %d (event %s)\n", res.FailureIndex, quoteUntrusted(res.FailureEventID))
				_, _ = fmt.Fprintf(out, "Reason: %s\n", printableUntrusted(res.FailureReason))
			default:
				_, _ = fmt.Fprintln(out, "Audit chain: VERIFICATION UNAVAILABLE - the database could not be safely read or verified (this is not evidence of tampering)")
				_, _ = fmt.Fprintf(out, "Reason: %s\n", printableUntrusted(res.Reason))
			}
			return failure
		},
	}
	verify.Flags().BoolVar(&asJSON, "json", false, "print the result as one JSON document")
	parent.AddCommand(verify)
	return parent
}
