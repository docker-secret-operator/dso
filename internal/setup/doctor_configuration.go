package setup

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// ConfigurationChecks covers DSO-DOCTOR-007 through DSO-DOCTOR-009.
type ConfigurationChecks struct {
	configPath string
	stat       func(string) (os.FileInfo, error)
	readFile   func(string) ([]byte, error)
}

func newConfigurationChecks(configPath string) *ConfigurationChecks {
	return &ConfigurationChecks{
		configPath: configPath,
		stat:       os.Stat,
		readFile:   os.ReadFile,
	}
}

func (cc *ConfigurationChecks) run(_ context.Context) []DoctorCheck {
	return []DoctorCheck{
		cc.checkConfigExists(),
		cc.checkConfigSyntax(),
		cc.checkConfigMode(),
	}
}

// DSO-DOCTOR-007: DSO configuration file present on disk.
func (cc *ConfigurationChecks) checkConfigExists() DoctorCheck {
	const id = "DSO-DOCTOR-007"
	const name = "Config file exists"
	desc := "DSO config file must exist at " + cc.configPath

	if _, err := cc.stat(cc.configPath); err != nil {
		if os.IsNotExist(err) {
			return failCheck(id, name, desc,
				"file not found at "+cc.configPath,
				"DSO has not been configured on this system",
				DoctorCritical, DoctorCatConfiguration,
				"Run docker dso setup to initialise DSO",
				"Or copy an existing config to "+cc.configPath,
			)
		}
		return failCheck(id, name, desc,
			"stat failed: "+err.Error(),
			"File system error preventing config access",
			DoctorHigh, DoctorCatConfiguration,
			"Check file system health and permissions on the parent directory",
		)
	}
	return passCheck(id, name, desc, "config file found at "+cc.configPath, DoctorCatConfiguration)
}

// DSO-DOCTOR-008: DSO configuration file is valid YAML.
func (cc *ConfigurationChecks) checkConfigSyntax() DoctorCheck {
	const id = "DSO-DOCTOR-008"
	const name = "Config syntax"
	desc := "DSO config at " + cc.configPath + " must be valid YAML"

	content, err := cc.readFile(cc.configPath)
	if err != nil {
		return infoCheck(id, name, desc,
			"file not readable — skipping syntax check",
			DoctorCatConfiguration,
		)
	}
	if len(content) == 0 {
		return warnCheck(id, name, desc,
			"config file is empty",
			"An empty config file will cause DSO to use defaults, which may be incorrect",
			DoctorCatConfiguration,
			"Run docker dso setup to generate a valid configuration",
		)
	}

	var node yaml.Node
	if err := yaml.Unmarshal(content, &node); err != nil {
		return failCheck(id, name, desc,
			fmt.Sprintf("YAML parse error: %s", err.Error()),
			"Config file contains invalid YAML",
			DoctorHigh, DoctorCatConfiguration,
			"Validate YAML syntax: cat "+cc.configPath+" | python3 -c 'import sys,yaml; yaml.safe_load(sys.stdin)'",
			"Or re-run docker dso setup to regenerate the config",
		)
	}
	return passCheck(id, name, desc, "config file is valid YAML", DoctorCatConfiguration)
}

// DSO-DOCTOR-009: DSO config file permissions are not overly permissive.
func (cc *ConfigurationChecks) checkConfigMode() DoctorCheck {
	const id = "DSO-DOCTOR-009"
	const name = "Config file mode"
	desc := "DSO config at " + cc.configPath + " should have mode 0600 or 0640"

	info, err := cc.stat(cc.configPath)
	if err != nil {
		return infoCheck(id, name, desc,
			"file not found — skipping mode check",
			DoctorCatConfiguration,
		)
	}

	// Only root (or, outside /etc, the invoking user) may own the config: its
	// owner can rewrite what the agent loads.
	if uid, _, ok := statOwner(info); ok && !trustedConfigOwner(cc.configPath, uid) {
		return failCheck(id, name, desc,
			fmt.Sprintf("config file is owned by untrusted uid %d", uid),
			"The file's owner can change which secrets and providers DSO uses",
			DoctorHigh, DoctorCatConfiguration,
			"Check the content, then: sudo chown root "+cc.configPath,
		)
	}

	mode := info.Mode().Perm()
	// Use a bitmask rather than numeric comparison: 0604 < 0640 numerically
	// but grants world-read (0004). Check for any world bits (0007) or
	// group-write (0020) — the only allowed group bit is group-read (0040).
	if mode&0027 != 0 {
		return warnCheck(id, name, desc,
			fmt.Sprintf("config mode is %04o — more permissive than the allowed 0640 (no world access, no group write)", mode),
			"Overly permissive config may expose secret provider credentials to other users",
			DoctorCatConfiguration,
			fmt.Sprintf("Tighten permissions: chown root:dso %[1]s && chmod 0640 %[1]s (or chmod 0600 %[1]s if the agent runs as the file owner)", cc.configPath),
		)
	}
	return passCheck(id, name, desc,
		fmt.Sprintf("config mode %04o is within recommended bounds", mode),
		DoctorCatConfiguration,
	)
}

func trustedConfigOwner(path string, uid uint32) bool {
	if uid == 0 {
		return true
	}
	if strings.HasPrefix(path, "/etc/") {
		return false
	}
	id := strconv.FormatUint(uint64(uid), 10)
	return id == strconv.Itoa(os.Geteuid()) || id == os.Getenv("SUDO_UID")
}
