package config

import (
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
)

// CentralConfig names the central stores the agent may use on a caller's behalf (OD-D44). It is the only
// source of their paths: no request can supply a database or key location.
type CentralConfig struct {
	Instances map[string]CentralInstance `yaml:"instances,omitempty"`
}

// CentralInstance is one explicitly configured central store. Paths are to files; no key or passphrase value
// appears in the configuration.
type CentralInstance struct {
	Database       string `yaml:"database"`
	KeyProvider    string `yaml:"key_provider"` // file | passphrase
	KeyFile        string `yaml:"key_file"`
	PassphraseFile string `yaml:"passphrase_file,omitempty"` // passphrase provider only; the agent never prompts
}

var centralInstanceName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// ValidCentralInstanceName reports whether name can identify a central instance.
func ValidCentralInstanceName(name string) bool { return centralInstanceName.MatchString(name) }

func (c CentralConfig) validate() error {
	names := make([]string, 0, len(c.Instances))
	for n := range c.Instances {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		in := c.Instances[n]
		if !ValidCentralInstanceName(n) {
			return fmt.Errorf("central instance %q: use lower-case letters, digits and '-'", n)
		}
		paths := map[string]string{"database": in.Database, "key_file": in.KeyFile}
		switch in.KeyProvider {
		case "file":
			if in.PassphraseFile != "" {
				return fmt.Errorf("central instance %q: passphrase_file applies only to key_provider passphrase", n)
			}
		case "passphrase":
			paths["passphrase_file"] = in.PassphraseFile
		default:
			return fmt.Errorf("central instance %q: key_provider must be 'file' or 'passphrase'", n)
		}
		for field, p := range paths {
			if !filepath.IsAbs(p) || filepath.Clean(p) != p {
				return fmt.Errorf("central instance %q: %s must be an absolute, clean path", n, field)
			}
		}
	}
	return nil
}
