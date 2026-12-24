package setup

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/docker-secret-operator/dso/internal/bootstrap"
	"github.com/docker-secret-operator/dso/internal/runtimedir"
	dsoConfig "github.com/docker-secret-operator/dso/pkg/config"
)

// Planner generates an InstallPlan from environment facts, validation results,
// and user options. It has one responsibility: describe what apply() must do.
//
// The Planner must never:
//   - execute filesystem operations
//   - perform validation
//   - detect environment facts
//   - print or prompt
//
// Everything after the Planner — preview, apply, rollback, resume, Doctor —
// must consume only InstallPlan. They must never inspect Environment directly.
type Planner struct{}

func newPlanner() *Planner { return &Planner{} }

// Plan builds the complete, immutable InstallPlan for the given environment
// and options. The ValidationResult is consumed for routing decisions (e.g.
// whether an existing config requires an upgrade path) but is never re-evaluated.
func (p *Planner) Plan(_ context.Context, env *Environment, vr *ValidationResult, opts SetupOptions) (*InstallPlan, error) {
	mode, provider := resolveEffective(env, opts)

	plan := &InstallPlan{
		ID:        generatePlanID(),
		Version:   1,
		Timestamp: time.Now(),
		Mode:      mode,
		Provider:  provider,
		DryRun:    opts.DryRun,
		Metadata:  map[string]string{"schema": "v1"},
	}

	ctr := &opCounter{}

	p.planDirectories(plan, env, mode, ctr)
	if err := p.planConfigFile(plan, env, mode, provider, vr, ctr, opts.ReplaceExistingConfig); err != nil {
		return nil, err
	}

	if mode == ModeAgent {
		if err := p.planService(plan, env, ctr, opts.ReplaceExistingConfig); err != nil {
			return nil, err
		}
		p.planDockerGroup(plan, env, ctr)
	}
	if opts.NonRoot {
		if mode != ModeAgent || env.User.InvokingUser == "" {
			return nil, fmt.Errorf("--enable-nonroot adds the user who ran sudo to the dso group: " +
				"it needs agent mode and 'sudo docker dso setup' run from that user's account")
		}
		plan.Groups = append(plan.Groups, GroupChange{
			ID:        ctr.nextGroup(),
			Name:      "dso",
			Operation: "add-member",
			Users:     []string{env.User.InvokingUser},
		})
	}

	plan.Summary = computeSummary(plan)
	return plan, nil
}

// ─── Directory planning ───────────────────────────────────────────────────────

func (p *Planner) planDirectories(plan *InstallPlan, env *Environment, mode SetupMode, ctr *opCounter) {
	configDir := configDirectory(env, mode)

	plan.Directories = append(plan.Directories, DirectoryChange{
		ID:        ctr.nextDir(),
		Path:      configDir,
		Mode:      configDirMode(mode),
		Owner:     configDirOwner(mode),
		Operation: "create",
	})
}

// ─── Config file planning ─────────────────────────────────────────────────────

func (p *Planner) planConfigFile(
	plan *InstallPlan,
	env *Environment,
	mode SetupMode,
	provider string,
	vr *ValidationResult,
	ctr *opCounter,
	replaceExisting bool,
) error {
	configDir := configDirectory(env, mode)
	configPath := filepath.Join(configDir, "dso.yaml")

	operation := "create"
	if isUpgrade(vr, configPath) {
		operation = "modify"
		// The generated file is a minimal stub (mode and provider only). Writing it over an
		// existing configuration silently destroys provider settings, secret mappings and
		// agent.owner_id, and losing the owner id orphans every container the agent created.
		// Replace only on the operator's explicit opt-in, and back the old file up first.
		if !replaceExisting {
			return fmt.Errorf("a DSO configuration already exists at %s and setup will not replace it: "+
				"re-run with --replace-config to replace it (the existing file is backed up first), "+
				"or edit it in place", configPath)
		}
	}

	yaml := renderConfigYAML(mode, provider, configDir)
	if _, err := dsoConfig.ParseAndValidate([]byte(yaml)); err != nil {
		return fmt.Errorf("cannot generate a configuration for provider %q: %w", provider, err)
	}
	plan.ConfigYAML = yaml

	plan.Files = append(plan.Files, FileChange{
		ID:        ctr.nextFile(),
		Path:      configPath,
		Content:   []byte(yaml),
		Mode:      configFileMode(mode),
		Owner:     configDirOwner(mode),
		Operation: operation,
		// Only a replacement of an existing file (which needed the opt-in) is backed up.
		BackupExisting: operation == "modify",
	})
	return nil
}

// ─── Service planning ─────────────────────────────────────────────────────────

const (
	dsoServiceName = "dso-agent.service"
	dsoServicePath = "/etc/systemd/system/" + dsoServiceName
)

var dsoServiceUnit = []byte(strings.Replace(strings.Replace(`[Unit]
Description=Docker Secret Operator Agent
Documentation=https://github.com/docker-secret-operator/dso
After=network.target docker.service
Requires=docker.service

[Service]
Type=simple
# Optional secrets for providers, e.g. VAULT_TOKEN (keep it root-owned, 0600).
EnvironmentFile=-/etc/dso/agent.env
ExecStart=/usr/local/bin/dso agent
# /run/dso is root:dso 0750. The agent also enforces this itself on every start;
# these directives only make systemd create it with the right mode first
# (shared with the bootstrap and repair units: runtimedir.UnitDirectives).
{{RUNTIME_DIRECTORY}}
Restart=on-failure
RestartSec=5s
# Shared sandbox directives (runtimedir.HardeningDirectives).
{{HARDENING}}

[Install]
WantedBy=multi-user.target
`, "{{RUNTIME_DIRECTORY}}\n", runtimedir.UnitDirectives, 1), "{{HARDENING}}\n", runtimedir.HardeningDirectives, 1))

func (p *Planner) planService(plan *InstallPlan, env *Environment, ctr *opCounter, replaceExisting bool) error {
	operation := "create"
	if env.ExistingDSO.ServiceInstalled {
		operation = "modify"
		// An installed unit may carry operator changes, so replacing a different
		// one needs the same opt-in as the configuration.
		if !replaceExisting && !bytes.Equal(env.ExistingDSO.ServiceUnit, dsoServiceUnit) {
			return fmt.Errorf("a different %s already exists and setup will not replace it: "+
				"re-run with --replace-config to replace it (the existing file is backed up first)", dsoServicePath)
		}
	}
	plan.Files = append(plan.Files, FileChange{
		ID:             ctr.nextFile(),
		Path:           dsoServicePath,
		Content:        dsoServiceUnit,
		Mode:           0644,
		Owner:          "root:root",
		Operation:      operation,
		BackupExisting: operation == "modify" && !bytes.Equal(env.ExistingDSO.ServiceUnit, dsoServiceUnit),
	})
	plan.Services = append(plan.Services,
		ServiceChange{
			ID:        ctr.nextService(),
			Name:      dsoServiceName,
			Operation: "enable",
		},
		ServiceChange{
			ID:        ctr.nextService(),
			Name:      dsoServiceName,
			Operation: "start",
		},
	)
	return nil
}

// ─── Group planning ───────────────────────────────────────────────────────────

func (p *Planner) planDockerGroup(plan *InstallPlan, env *Environment, ctr *opCounter) {
	// When running as root in agent mode, ensure the dso group exists so that
	// non-root access can be configured post-install.
	if env.User.IsRoot {
		plan.Groups = append(plan.Groups, GroupChange{
			ID:        ctr.nextGroup(),
			Name:      "dso",
			Operation: "create",
		})
	}
}

// ─── Helpers ─────────────────────────────────────────────────────────────────

// resolveEffective returns the mode and provider that will be used, applying
// computeRecommendation as a fallback when the user left either unspecified.
func resolveEffective(env *Environment, opts SetupOptions) (SetupMode, string) {
	recMode, recProvider := computeRecommendation(env)

	mode := opts.Mode
	if mode == "" {
		mode = recMode
	}
	provider := opts.Provider
	if provider == "" {
		provider = recProvider
	}
	return mode, provider
}

// computeRecommendation derives the best mode and provider from detected
// capabilities. Provider priority: aws > azure > vault > local.
// Moved here from engine.go in Phase 4; Phase 5+ consume it through the plan.
func computeRecommendation(env *Environment) (SetupMode, string) {
	mode := ModeLocal
	if env.Capabilities.SupportsAgentMode {
		mode = ModeAgent
	}

	provider := "local"
	if env.Providers.Vault.Detected {
		provider = "vault"
	}
	if env.Providers.Azure.Detected {
		provider = "azure"
	}
	if env.Providers.AWS.Detected {
		provider = "aws"
	}

	return mode, provider
}

// configDirectory returns the directory where the DSO config file will live.
func configDirectory(env *Environment, mode SetupMode) string {
	if mode == ModeAgent || env.User.IsRoot {
		return "/etc/dso"
	}
	home := env.User.HomeDir
	if home == "" {
		home = "/root"
	}
	return filepath.Join(home, ".dso")
}

func configDirMode(mode SetupMode) os.FileMode {
	if mode == ModeAgent {
		return bootstrap.EtcDirMode // the one contract: root:dso 0750 (bootstrap and repair agree)
	}
	return 0700
}

func configDirOwner(mode SetupMode) string {
	if mode == ModeAgent {
		return "root:dso"
	}
	return ""
}

func configFileMode(mode SetupMode) os.FileMode {
	if mode == ModeAgent {
		return 0640
	}
	return 0600
}

// isUpgrade returns true when the ValidationResult contains an existing-config
// info issue for the given config path, indicating an upgrade rather than a
// fresh install.
func isUpgrade(vr *ValidationResult, configPath string) bool {
	if vr == nil {
		return false
	}
	for _, issue := range vr.InCategory(CategoryConfiguration) {
		if issue.Code == CodeExistingInstallationFound &&
			containsPath(issue.Message, configPath) {
			return true
		}
	}
	return false
}

// containsPath reports whether msg references path as a whole path segment,
// not merely as a prefix of a longer path. This prevents "/etc/dso/dso.yaml"
// from falsely matching a message about "/etc/dso/dso.yaml-backup".
func containsPath(msg, path string) bool {
	if len(path) == 0 {
		return false
	}
	idx := strings.Index(msg, path)
	if idx < 0 {
		return false
	}
	// Ensure the match is not immediately followed by a path-extending character.
	end := idx + len(path)
	if end < len(msg) {
		next := msg[end]
		if next != ' ' && next != '\t' && next != '\n' && next != '"' && next != '\'' {
			return false
		}
	}
	return true
}

// renderConfigYAML produces a minimal configuration in the loader's schema.
// "local" is not a provider type: local setups get a file provider.
func renderConfigYAML(mode SetupMode, provider, configDir string) string {
	body := "    type: " + provider + "\n"
	if provider == "local" {
		body = "    type: file\n    config:\n      path: " + strconv.Quote(filepath.Join(configDir, "secrets")) + "\n"
	}
	return fmt.Sprintf(`# DSO configuration — generated by dso setup
# Edit this file or re-run: dso setup
version: "1"
runtime:
  mode: %s
providers:
  %s:
%s`, mode, provider, body)
}

func generatePlanID() string {
	return fmt.Sprintf("plan-%s", time.Now().Format("20060102-150405.000000000"))
}

// ─── Summary computation ──────────────────────────────────────────────────────

// computeSummary derives aggregate counts from a fully-built plan.
// Called once at the end of Plan(); preview only renders, never recomputes.
func computeSummary(plan *InstallPlan) PlanSummary {
	s := PlanSummary{}

	for _, d := range plan.Directories {
		s.TotalOperations++
		switch d.Operation {
		case "create":
			s.CreateCount++
		case "modify":
			s.ModifyCount++
		case "delete":
			s.DeleteCount++
		}
	}
	for _, f := range plan.Files {
		s.TotalOperations++
		switch f.Operation {
		case "create":
			s.CreateCount++
		case "modify":
			s.ModifyCount++
		case "delete":
			s.DeleteCount++
		}
	}
	// Permissions are always modifications of existing state.
	for range plan.Permissions {
		s.TotalOperations++
		s.ModifyCount++
	}
	for _, svc := range plan.Services {
		s.TotalOperations++
		switch svc.Operation {
		case "create", "enable", "start":
			s.CreateCount++
		case "stop", "disable":
			s.DeleteCount++
		}
	}
	for _, g := range plan.Groups {
		s.TotalOperations++
		switch g.Operation {
		case "create":
			s.CreateCount++
		case "add-member":
			s.ModifyCount++
		case "delete":
			s.DeleteCount++
		}
	}

	s.RequiresRoot = plan.Mode == ModeAgent || len(plan.Services) > 0 || len(plan.Groups) > 0
	s.EstimatedTime = time.Duration(s.TotalOperations) * 2 * time.Second

	return s
}

// ─── Operation counter ────────────────────────────────────────────────────────

// opCounter issues sequential, type-prefixed IDs for plan operations.
// IDs appear in preview output, logs, and rollback traces.
type opCounter struct {
	dirs     int
	files    int
	services int
	groups   int
}

func (c *opCounter) nextDir() string  { c.dirs++; return fmt.Sprintf("DIR-%03d", c.dirs) }
func (c *opCounter) nextFile() string { c.files++; return fmt.Sprintf("FILE-%03d", c.files) }
func (c *opCounter) nextService() string {
	c.services++
	return fmt.Sprintf("SERVICE-%03d", c.services)
}
func (c *opCounter) nextGroup() string { c.groups++; return fmt.Sprintf("GROUP-%03d", c.groups) }
