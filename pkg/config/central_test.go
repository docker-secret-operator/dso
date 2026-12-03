package config

import "testing"

func TestCentralConfigValidation(t *testing.T) {
	ok := CentralInstance{Database: "/var/c.db", KeyProvider: "file", KeyFile: "/etc/k"}
	if err := (CentralConfig{Instances: map[string]CentralInstance{"main": ok}}).validate(); err != nil {
		t.Fatal(err)
	}
	for name, in := range map[string]CentralInstance{
		"relative database": {Database: "c.db", KeyProvider: "file", KeyFile: "/etc/k"},
		"unclean path":      {Database: "/var/../c.db", KeyProvider: "file", KeyFile: "/etc/k"},
		"no provider":       {Database: "/c.db", KeyFile: "/etc/k"},
		"no key":            {Database: "/c.db", KeyProvider: "file"},
		"passphrase prompt": {Database: "/c.db", KeyProvider: "passphrase", KeyFile: "/k"},
		"stray passphrase":  {Database: "/c.db", KeyProvider: "file", KeyFile: "/k", PassphraseFile: "/p"},
		"connection string": {Database: "postgres://h/db", KeyProvider: "file", KeyFile: "/k"},
	} {
		if (CentralConfig{Instances: map[string]CentralInstance{"main": in}}).validate() == nil {
			t.Error(name, "accepted")
		}
	}
	if (CentralConfig{Instances: map[string]CentralInstance{"../x": ok}}).validate() == nil {
		t.Error("instance name accepted")
	}
}
