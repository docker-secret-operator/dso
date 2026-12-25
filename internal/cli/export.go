package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/docker-secret-operator/dso/internal/injector"
	"github.com/docker-secret-operator/dso/pkg/config"
	"github.com/spf13/cobra"
)

func NewExportCmd() *cobra.Command {
	var format, output string
	var overwrite bool
	cmd := &cobra.Command{
		Use:   "export",
		Short: "Export injected secrets for local CI or testing",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfgPath := ResolveConfig()
			cfg, err := config.LoadConfig(cfgPath)
			if err != nil {
				return fmt.Errorf("config load failed: %w", err)
			}

			socketPath := "/run/dso/dso.sock"
			if custom := os.Getenv("DSO_SOCKET_PATH"); custom != "" {
				socketPath = custom
			}

			client, err := injector.NewAgentClient(socketPath)
			if err != nil {
				return fmt.Errorf("agent connection failed. Is the DSO agent running? error: %w", err)
			}
			defer func() { _ = client.Close() }()

			if format != "env" {
				return fmt.Errorf("unsupported format %q (only \"env\" is supported)", format)
			}

			injectedEnvs, err := client.FetchAllEnvs(cfg)
			if err != nil {
				return fmt.Errorf("injection failed: %w", err)
			}

			if err := checkEnvFileEntries(injectedEnvs); err != nil {
				return err
			}

			// G304: Ensure the output path is safe and does not escape the current directory
			safePath, err := config.IsSafePath("", output)
			if err != nil {
				return fmt.Errorf("%w", err)
			}

			fmt.Fprintf(os.Stderr, "⚠️  WARNING: writing PLAINTEXT secrets to %s (mode 0600). Never commit this file: add it to .gitignore, keep it out of images and backups, and delete it when no longer needed.\n", output)

			err = writeExportFile(safePath, overwrite, func(w io.Writer) error {
				keys := make([]string, 0, len(injectedEnvs))
				for k := range injectedEnvs {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				for _, k := range keys {
					if _, err := fmt.Fprintf(w, "%s=%s\n", k, injectedEnvs[k]); err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				return fmt.Errorf("export failed: %w", err)
			}
			fmt.Printf("Secrets successfully exported to %s format at: %s\n", format, output)
			return nil
		},
	}
	cmd.Flags().StringVarP(&format, "format", "f", "env", "Output format (env)")
	cmd.Flags().StringVarP(&output, "output", "o", ".env.local", "Output file destination")
	cmd.Flags().BoolVar(&overwrite, "overwrite", false, "Replace the output file if it already exists (default: refuse). The replacement is atomic and always mode 0600")
	return cmd
}

// checkEnvFileEntries refuses entries an env file cannot carry: Docker's
// --env-file is line based with no quoting or escaping, so a line break would
// corrupt the value or define further variables. Values are never echoed.
func checkEnvFileEntries(envs map[string]string) error {
	for k, v := range envs {
		if strings.ContainsAny(k, "=\n\r\x00") {
			return fmt.Errorf("cannot export: variable name %q is not valid in an env file", k)
		}
		if strings.ContainsAny(v, "\n\r\x00") {
			return fmt.Errorf("cannot export %s: its value contains a line break or NUL byte, which the env format cannot represent (nothing was written; use file injection for this secret)", k)
		}
	}
	return nil
}

// writeExportFile writes a plaintext secrets file with owner-only permissions
// and without ever clobbering data by accident.
//
//   - Default (overwrite=false): the file is created with O_EXCL, which is
//     atomic in the kernel, so there is no check-then-create race and a
//     pre-existing file (or symlink, even a dangling one) is never opened. If
//     writing fails, the file this call created is removed.
//   - overwrite=true: content goes to a fresh 0600 temp file in the same
//     directory and is renamed over the target, so a failed export leaves the
//     previous file untouched and the result is always 0600 regardless of the
//     old file's mode. A symlink at the target is replaced, not followed.
//
// A crash between creating the file and finishing the write can leave a
// partial file in the default mode; it contains only a prefix of the secrets
// and is owner-readable only.
func writeExportFile(path string, overwrite bool, write func(io.Writer) error) (err error) {
	if !overwrite {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- path is constrained by config.IsSafePath.
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				return fmt.Errorf("refusing to overwrite existing file %s (re-run with --overwrite to replace it)", path)
			}
			return fmt.Errorf("failed to create output file %s: %w", path, err)
		}
		if err := finishExport(f, write); err != nil {
			_ = os.Remove(path) // we created it above via O_EXCL
			return err
		}
		return nil
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("failed to create temporary output file: %w", err)
	}
	tmpName := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("failed to restrict output file permissions: %w", err)
	}
	if err := finishExport(tmp, write); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("failed to replace output file %s: %w", path, err)
	}
	return nil
}

// finishExport writes, syncs and closes f, closing it on every path.
func finishExport(f *os.File, write func(io.Writer) error) error {
	if err := write(f); err != nil {
		_ = f.Close()
		return fmt.Errorf("failed to write output file: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("failed to sync output file: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("failed to close output file: %w", err)
	}
	return nil
}
