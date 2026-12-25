package bootstrap

import (
	"context"
	"fmt"
	"os"
	"os/user"
	"strconv"

	"gopkg.in/yaml.v3"
)

// safeString extracts a string from a map, returning an error if the key is
// missing or its value is not a string. Prevents panic from bare type assertions
// on provider config maps that may be missing required fields.
func safeString(m map[string]interface{}, key string) (string, error) {
	v, ok := m[key]
	if !ok {
		return "", fmt.Errorf("provider config missing required field %q", key)
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("provider config field %q is not a string (got %T)", key, v)
	}
	return s, nil
}

// vaultTokenWarning tells the operator where the token goes: generated configs
// carry none, and the Vault plugin reads VAULT_TOKEN.
const vaultTokenWarning = "Vault secrets need VAULT_TOKEN"

// AgentBootstrapper handles agent mode (cloud/production) bootstrap
type AgentBootstrapper struct {
	logger     Logger
	detector   *CloudDetector
	validator  *ConfigValidator
	prompter   *InteractivePrompter
	provCfg    *ProviderConfigHandler
	cfgBuilder *ConfigBuilder
	fsOps      *FilesystemOps
	svc        *SystemdManager
	perm       *PermissionManager
}

// NewAgentBootstrapper creates a new agent bootstrapper
func NewAgentBootstrapper(logger Logger, opts *BootstrapOptions) *AgentBootstrapper {
	return &AgentBootstrapper{
		logger:     logger,
		detector:   NewCloudDetector(opts.Timeout, logger),
		validator:  NewConfigValidator(logger),
		prompter:   NewInteractivePrompter(logger),
		provCfg:    NewProviderConfigHandler(logger),
		cfgBuilder: NewConfigBuilder(),
		fsOps:      NewFilesystemOps(logger, opts.DryRun),
		svc:        NewSystemdManager(logger, opts.DryRun),
		perm:       NewPermissionManager(logger, opts.DryRun),
	}
}

// Bootstrap orchestrates the agent mode bootstrap process
func (ab *AgentBootstrapper) Bootstrap(ctx context.Context, opts *BootstrapOptions) (*BootstrapResult, error) {
	ab.logger.Info("Starting agent mode bootstrap")

	// Step 1: Validate options
	if err := ab.validator.ValidateBootstrapOptions(opts); err != nil {
		return nil, err
	}

	// Step 2: Get current user info
	currentUser, err := ab.validator.GetCurrentUser()
	if err != nil {
		return nil, err
	}
	ab.logger.Info("Current user", "username", currentUser.Username, "uid", currentUser.UID, "gid", currentUser.GID)

	// Step 3: Detect cloud provider (reuse cached result if available)
	cloudInfo := opts.CloudInfo
	if cloudInfo == nil {
		var err error
		cloudInfo, err = ab.detector.DetectCloudProvider(ctx)
		if err != nil {
			return nil, err
		}
	}

	// Resolve the config path now so an existing configuration is refused BEFORE any prompt
	// or change (from options/context, with the standard fallback).
	configPath := "/etc/dso/dso.yaml" // Default path
	if opts.Context != nil {
		if val := opts.Context.Value(ConfigPathContextKey); val != nil {
			if path, ok := val.(string); ok && path != "" {
				configPath = path
			}
		}
	}
	if err := refuseExistingConfig(configPath, opts.ReplaceExistingConfig); err != nil {
		return nil, ErrPathValidation("bootstrap", configPath, err.Error())
	}

	// Step 4: Collect configuration from user
	builder, err := ab.collectConfiguration(ctx, opts, cloudInfo)
	if err != nil {
		return nil, err
	}

	// Build configuration
	config, err := builder.Build()
	if err != nil {
		return nil, err
	}

	// Validate final configuration
	if err := ab.validator.ValidateConfig(config); err != nil {
		return nil, err
	}

	// Step 5: Generate YAML with template and examples
	configYAML, err := builder.BuildYAMLWithTemplate()
	if err != nil {
		return nil, err
	}

	// Validate YAML
	if err := ab.validator.ValidateYAML(configYAML); err != nil {
		return nil, err
	}

	// Step 6: Validate directories can be created
	if err := ab.validator.ValidateDirectories(ctx, ab.fsOps); err != nil {
		return nil, err
	}

	// Step 7: Verify systemd is available
	if err := ab.svc.VerifySystemd(ctx); err != nil {
		return nil, err
	}

	// Step 8: Build and execute transaction
	ab.logger.Debug("Using config path", "path", configPath)

	// An opted-in replacement keeps the previous file as a backup; no backup, no replace.
	if backup, err := backupExistingConfig(configPath); err != nil {
		return nil, ErrFileWrite("bootstrap", configPath, err)
	} else if backup != "" {
		ab.logger.Info("Existing configuration backed up", "backup", backup)
	}

	// Determine DSO group ID (placeholder - would be looked up or created)
	dsoGID := 1001 // Typical DSO group ID

	tx := BuildBootstrapTransaction(ab.logger, ab.fsOps, ab.svc, ab.perm,
		configPath, configYAML, currentUser.UID, currentUser.GID, dsoGID)

	if err := tx.Execute(ctx); err != nil {
		return nil, ErrRollback("bootstrap", "transaction_execution", err)
	}

	// Step 8a: Verify required provider plugins
	warnings := []string{}
	requiredProviders := GetRequiredProviders(builder.GetProviders())
	for _, p := range requiredProviders {
		if p == ProviderVault {
			warnings = append(warnings, vaultTokenWarning+": put VAULT_TOKEN=<token> in /etc/dso/agent.env (root, 0600), then: sudo systemctl restart dso-agent")
		}
	}
	if len(requiredProviders) > 0 {
		ab.logger.Info("Installing provider plugins", "providers", requiredProviders)
		pluginInstaller := NewProviderPluginInstaller(ab.logger, opts.DryRun)
		if err := pluginInstaller.InstallProviderPlugins(ctx, requiredProviders); err != nil {
			ab.logger.Warn("Provider plugin verification failed, continuing anyway",
				"error", err.Error())
			// Not fatal: the agent refuses unverified plugins by itself.
			warnings = append(warnings, fmt.Sprintf("Provider plugins: %v", err))
		}
	}

	// Step 9: Configure non-root access if requested
	warnings = append(warnings, ab.nonRootAccess(opts.EnableNonRootAccess, os.Geteuid(), os.Getenv("SUDO_USER"))...)

	// Step 10: Add next steps for configuration
	warnings = append(warnings, "🔧 NEXT STEPS:")
	warnings = append(warnings, "1. Edit configuration: nano /etc/dso/dso.yaml")
	warnings = append(warnings, "2. Add your secrets under the 'secrets:' section (see examples)")
	warnings = append(warnings, "3. Configure environment variable mappings for each secret")
	warnings = append(warnings, "4. Validate configuration: docker dso config validate")
	warnings = append(warnings, "5. Restart service after editing config: sudo systemctl restart dso-agent")
	warnings = append(warnings, "6. Monitor status: docker dso status")

	// Step 10: Display completion message
	if opts.NonInteractive {
		ab.logger.Info("Agent bootstrap completed successfully")
	} else {
		_ = ab.prompter.DisplayCompletionMessage(configPath, ModeAgent)
	}

	// Return result
	return &BootstrapResult{
		ConfigPath:     configPath,
		ServicePath:    "/etc/systemd/system/dso-agent.service",
		PermissionsSet: true,
		Warnings:       warnings,
	}, nil
}

// lookupUserByName is replaced in tests.
var lookupUserByName = user.Lookup

// nonRootAccess grants CLI access to the human who invoked bootstrap: under
// sudo the process user is root, so that is SUDO_USER.
func (ab *AgentBootstrapper) nonRootAccess(enable bool, euid int, sudoUser string) []string {
	uid, name := euid, ""
	lookup := func() (*user.User, error) { return user.LookupId(strconv.Itoa(euid)) }
	if euid == 0 && sudoUser != "" {
		lookup = func() (*user.User, error) { return lookupUserByName(sudoUser) }
	}
	if u, err := lookup(); err == nil {
		if id, err := strconv.Atoi(u.Uid); err == nil {
			uid, name = id, u.Username
		}
	}

	if uid == 0 || name == "" {
		if !enable {
			return nil
		}
		ab.logger.Warn("Non-root access requested but no invoking non-root user found", "sudo_user", sudoUser)
		return []string{"--enable-nonroot did nothing: no invoking non-root user found (SUDO_USER). Run it with sudo from that user's account, or: sudo usermod -aG dso,docker <user>"}
	}
	if !enable {
		return []string{fmt.Sprintf("To enable non-root CLI access for %s, run: sudo docker dso bootstrap agent --enable-nonroot", name)}
	}

	ab.logger.Info("Configuring non-root access for user", "uid", uid, "username", name)
	if err := ab.perm.ConfigureNonRootAccess(uid); err != nil {
		ab.logger.Warn("Non-root access configuration had issues", "error", err.Error())
		return []string{fmt.Sprintf("Non-root access setup: %v", err)}
	}
	return []string{fmt.Sprintf("User %s configured for non-root access - log out and log back in to apply group changes", name)}
}

// collectConfiguration gathers configuration from user or arguments
func (ab *AgentBootstrapper) collectConfiguration(ctx context.Context, opts *BootstrapOptions, cloudInfo *CloudProviderInfo) (*ConfigBuilder, error) {
	builder := NewConfigBuilder().
		WithVersion("v1.0.0").
		WithMode(ModeAgent)

	var provider string

	// Determine provider
	if opts.Provider != "" {
		// User specified provider
		provider = opts.Provider
		ab.logger.Info("Using specified provider", "provider", provider)
	} else if cloudInfo.Detected {
		// Cloud provider detected - auto-use without confirmation
		provider = cloudInfo.Provider
		ab.logger.Info("Using detected cloud provider", "provider", provider)
	} else {
		// No cloud detection, ask user
		if opts.NonInteractive {
			return nil, ErrConfigValidation("bootstrap", "no provider specified and not in interactive mode")
		}

		p, err := ab.prompter.PromptProviderSelection()
		if err != nil {
			return nil, ErrInteractivePrompt("bootstrap", err)
		}
		provider = p
	}

	// Validate provider is not empty
	if provider == "" {
		return nil, ErrConfigValidation("bootstrap", "no provider selected")
	}

	// Configure provider-specific settings
	// Try to use detected cloud metadata first
	providerConfig := ab.getProviderConfigWithMetadata(provider, cloudInfo, opts)
	if providerConfig == nil {
		return nil, ErrConfigValidation("bootstrap", fmt.Sprintf("failed to configure provider: %s", provider))
	}

	switch provider {
	case ProviderAWS:
		name, err := safeString(providerConfig, "name")
		if err != nil {
			return nil, ErrConfigValidation("bootstrap", err.Error())
		}
		region, err := safeString(providerConfig, "region")
		if err != nil {
			return nil, ErrConfigValidation("bootstrap", err.Error())
		}
		builder.WithAWSProvider(name, region)
	case ProviderAzure:
		name, err := safeString(providerConfig, "name")
		if err != nil {
			return nil, ErrConfigValidation("bootstrap", err.Error())
		}
		vaultURL, err := safeString(providerConfig, "vault_url")
		if err != nil {
			return nil, ErrConfigValidation("bootstrap", err.Error())
		}
		builder.WithAzureProvider(name, vaultURL)
	case ProviderHuawei:
		name, err := safeString(providerConfig, "name")
		if err != nil {
			return nil, ErrConfigValidation("bootstrap", err.Error())
		}
		region, err := safeString(providerConfig, "region")
		if err != nil {
			return nil, ErrConfigValidation("bootstrap", err.Error())
		}
		projectID, err := safeString(providerConfig, "project_id")
		if err != nil {
			return nil, ErrConfigValidation("bootstrap", err.Error())
		}
		builder.WithHuaweiProvider(name, region, projectID)
	case ProviderVault:
		name, err := safeString(providerConfig, "name")
		if err != nil {
			return nil, ErrConfigValidation("bootstrap", err.Error())
		}
		address, err := safeString(providerConfig, "address")
		if err != nil {
			return nil, ErrConfigValidation("bootstrap", err.Error())
		}
		builder.WithVaultProviderConfig(name, map[string]string{"address": address})
	default:
		return nil, ErrConfigValidation("bootstrap", fmt.Sprintf("unknown provider: %s", provider))
	}

	// Configure secrets (if provided via options, otherwise skip for manual configuration)
	if len(opts.Secrets) > 0 {
		// Secrets provided via options (e.g., from CI/CD)
		for _, secret := range opts.Secrets {
			builder.WithSecret(secret.Name, secret.Provider, secret.Mappings)
		}
	}
	// Note: Secrets are NOT prompted interactively. Users configure them manually in /etc/dso/dso.yaml
	// This provides better UX and avoids confusing interactive prompts with provider-specific formats

	// Check for builder errors immediately
	if builder.HasErrors() {
		errs := builder.GetErrors()
		return nil, ErrConfigValidation("bootstrap", fmt.Sprintf("configuration errors: %v", errs))
	}

	// Add default injection and rotation settings
	builder.WithDefaults(
		&InjectionConfig{Type: "env"},
		&RotationConfig{Enabled: true, Strategy: "restart"},
	)

	return builder, nil
}

// BootstrapNonInteractive performs non-interactive (CI/automation) bootstrap
func (ab *AgentBootstrapper) BootstrapNonInteractive(ctx context.Context, opts *BootstrapOptions) (*BootstrapResult, error) {
	ab.logger.Info("Starting non-interactive agent bootstrap")

	// For CI mode, use provided options directly
	opts.NonInteractive = true
	opts.Force = true // Skip confirmations

	return ab.Bootstrap(ctx, opts)
}

// GetBootstrapYAML returns the generated YAML for inspection before apply
func (ab *AgentBootstrapper) GetBootstrapYAML(ctx context.Context, opts *BootstrapOptions) (string, error) {
	// Detect cloud provider (reuse cached result if available)
	cloudInfo := opts.CloudInfo
	if cloudInfo == nil {
		var err error
		cloudInfo, err = ab.detector.DetectCloudProvider(ctx)
		if err != nil {
			return "", err
		}
	}

	// Collect configuration (non-interactive)
	opts.NonInteractive = true
	builder, err := ab.collectConfiguration(ctx, opts, cloudInfo)
	if err != nil {
		return "", err
	}

	// Return YAML
	return builder.BuildYAMLString()
}

// getProviderConfigWithMetadata extracts configuration from cloud metadata and options
func (ab *AgentBootstrapper) getProviderConfigWithMetadata(provider string, cloudInfo *CloudProviderInfo, opts *BootstrapOptions) map[string]interface{} {
	config := make(map[string]interface{})

	switch provider {
	case ProviderAWS:
		// AWS: Use instance ID or default name
		name := "aws-provider"
		if cloudInfo.Detected && cloudInfo.Metadata["instance_id"] != "" {
			name = "aws-" + cloudInfo.Metadata["instance_id"][:8]
		}

		// Use region from options if provided, otherwise try environment or default
		region := opts.AWSRegion
		if region == "" {
			region = os.Getenv("AWS_REGION")
		}
		if region == "" {
			region = os.Getenv("AWS_DEFAULT_REGION")
		}
		if region == "" && !opts.NonInteractive {
			// Prompt user for region if not found
			var err error
			region, err = ab.prompter.PromptAWSRegion()
			if err != nil {
				ab.logger.Error("Failed to prompt for AWS region", "error", err.Error())
				return nil
			}
		}
		if region == "" {
			region = "us-east-1" // Default fallback
		}

		ab.logger.Info("AWS provider configured", "name", name, "region", region)
		config["name"] = name
		config["region"] = region
		return config

	case ProviderAzure:
		// Azure: Use default name
		name := "azure-provider"

		// Use vault URL from options if provided, otherwise try environment
		vaultURL := opts.AzureVaultURL
		if vaultURL == "" {
			vaultURL = os.Getenv("AZURE_VAULT_URL")
		}
		if vaultURL == "" && !opts.NonInteractive {
			// Prompt user for vault URL
			var err error
			vaultURL, err = ab.prompter.PromptAzureVaultURL()
			if err != nil {
				ab.logger.Error("Failed to prompt for Azure Vault URL", "error", err.Error())
				return nil
			}
		}
		if vaultURL == "" {
			ab.logger.Error("Azure Vault URL not provided")
			return nil
		}

		ab.logger.Info("Azure provider configured", "name", name, "vault_url", vaultURL)
		config["name"] = name
		config["vault_url"] = vaultURL
		return config

	case ProviderHuawei:
		// Huawei: Use default name
		name := "huawei-provider"

		// Use region and project ID from options if provided
		region := opts.HuaweiRegion
		projectID := opts.HuaweiProjectID

		// Try environment variables
		if region == "" {
			region = os.Getenv("HUAWEI_REGION")
		}
		if projectID == "" {
			projectID = os.Getenv("HUAWEI_PROJECT_ID")
		}

		// Prompt if needed
		if (region == "" || projectID == "") && !opts.NonInteractive {
			var err error
			region, projectID, err = ab.prompter.PromptHuaweiRegionAndProject()
			if err != nil {
				ab.logger.Error("Failed to prompt for Huawei configuration", "error", err.Error())
				return nil
			}
		}

		// Apply defaults if still empty
		if region == "" {
			region = "cn-north-4"
		}
		if projectID == "" {
			ab.logger.Error("Huawei project ID not provided")
			return nil
		}

		ab.logger.Info("Huawei provider configured", "name", name, "region", region)
		config["name"] = name
		config["region"] = region
		config["project_id"] = projectID
		return config

	case ProviderVault:
		// Vault: Must have address (can't auto-detect self-hosted)
		name := "vault-provider"

		// Use vault address from options if provided, otherwise try environment
		vaultAddr := opts.VaultAddress
		if vaultAddr == "" {
			vaultAddr = os.Getenv("VAULT_ADDR")
		}
		if vaultAddr == "" && !opts.NonInteractive {
			// Prompt user for vault address
			var err error
			vaultAddr, err = ab.prompter.PromptVaultAddress()
			if err != nil {
				ab.logger.Error("Failed to prompt for Vault address", "error", err.Error())
				return nil
			}
		}
		if vaultAddr == "" {
			ab.logger.Error("Vault address not provided")
			return nil
		}

		ab.logger.Info("Vault provider configured", "name", name, "address", vaultAddr)
		config["name"] = name
		config["address"] = vaultAddr
		return config

	default:
		ab.logger.Error("Unknown provider", "provider", provider)
		return nil
	}
}

// ValidateConfiguration validates a configuration without executing bootstrap
func (ab *AgentBootstrapper) ValidateConfiguration(ctx context.Context, yamlContent []byte) error {
	var config Config
	if err := yaml.Unmarshal(yamlContent, &config); err != nil {
		return ErrConfigValidation("validation", fmt.Sprintf("YAML unmarshal failed: %v", err))
	}

	return ab.validator.ValidateConfig(&config)
}
