package watcher

import (
	"errors"
	"strings"
	"testing"

	dsoConfig "github.com/docker-secret-operator/dso/pkg/config"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
)

func TestComposeReplaceable(t *testing.T) {
	const old = "synthetic-old-value"
	r := &ReloaderController{Config: &dsoConfig.Config{Secrets: []dsoConfig.SecretMapping{
		{Name: "db", Inject: dsoConfig.InjectionConfig{Type: "env"}, Mappings: map[string]string{"password": "DB_PASSWORD"}},
		{Name: "tls", Inject: dsoConfig.InjectionConfig{Type: "file", Path: "/run/secrets/dso/tls"}, Mappings: map[string]string{"key": "TLS"}},
	}}}
	compose := map[string]string{composeProjectLabel: "app"}
	inspected := func(env []string, labels map[string]string, cmd []string) container.InspectResponse {
		return container.InspectResponse{ContainerJSONBase: &container.ContainerJSONBase{ID: "c", HostConfig: &container.HostConfig{}},
			Config: &container.Config{Env: env, Labels: labels, Cmd: cmd}}
	}
	check := func(env []string, labels map[string]string, cmd []string, secrets ...string) error {
		return r.composeReplaceable(&TargetContainer{Secrets: secrets}, inspected(env, labels, cmd))
	}
	good := []string{"DB_PASSWORD=" + old, "OTHER=x"}
	if err := check(good, compose, []string{"serve"}, "db", "tls"); err != nil {
		t.Fatal(err)
	}
	if err := check(nil, nil, nil, "db"); err != nil {
		t.Fatal("a standalone container is not subject to the compose rules:", err)
	}
	for name, err := range map[string]error{
		"mapped variable absent": check([]string{"DATABASE_URL=postgres://" + old}, compose, nil, "db"),
		"derived variable":       check(append(good, "DATABASE_URL=postgres://u:"+old+"@h"), compose, nil, "db"),
		"duplicated value":       check(append(good, "COPY="+old), compose, nil, "db"),
		"label":                  check(good, map[string]string{composeProjectLabel: "app", "x": old}, nil, "db"),
		"command":                check(good, compose, []string{"--password=" + old}, "db"),
	} {
		if !errors.Is(err, ErrComposeNotReplaceable) {
			t.Error(name, err)
		} else if strings.Contains(err.Error(), old) {
			t.Error(name, "leaks the value")
		}
	}
}

// OD-D43: whatever cannot be established refuses: configuration, mapping, distinct destinations, identity and
// preservable volumes.
func TestComposeReplaceable_UnestablishedIsRefused(t *testing.T) {
	env := func(maps map[string]string) dsoConfig.SecretMapping {
		return dsoConfig.SecretMapping{Name: "db", Inject: dsoConfig.InjectionConfig{Type: "env"}, Mappings: maps}
	}
	file := func(name, path string) dsoConfig.SecretMapping {
		return dsoConfig.SecretMapping{Name: name, Inject: dsoConfig.InjectionConfig{Type: "file", Path: path}, Mappings: map[string]string{"v": "V"}}
	}
	base := func() container.InspectResponse {
		return container.InspectResponse{ContainerJSONBase: &container.ContainerJSONBase{ID: "c", HostConfig: &container.HostConfig{}},
			Config: &container.Config{Env: []string{"A=1"}, Labels: map[string]string{composeProjectLabel: "p"}}}
	}
	anonymous := base()
	anonymous.Mounts = []container.MountPoint{{Type: mount.TypeVolume, Destination: "/data"}}
	named := base()
	named.HostConfig.Binds = []string{"vol:/data:rw"}
	named.Mounts = anonymous.Mounts
	noIdentity := base()
	noIdentity.ID = ""
	mapped := env(map[string]string{"k": "A"})
	for name, c := range map[string]struct {
		cfg     *dsoConfig.Config
		in      container.InspectResponse
		secrets []string
		ok      bool
	}{
		"direct env":         {&dsoConfig.Config{Secrets: []dsoConfig.SecretMapping{mapped}}, base(), []string{"db"}, true},
		"direct file":        {&dsoConfig.Config{Secrets: []dsoConfig.SecretMapping{file("tls", "/run/secrets/dso/t")}}, base(), []string{"tls"}, true},
		"declared volume":    {&dsoConfig.Config{Secrets: []dsoConfig.SecretMapping{mapped}}, named, []string{"db"}, true},
		"no configuration":   {nil, base(), []string{"db"}, false},
		"no secrets":         {&dsoConfig.Config{}, base(), nil, false},
		"unknown secret":     {&dsoConfig.Config{}, base(), []string{"db"}, false},
		"no mapping":         {&dsoConfig.Config{Secrets: []dsoConfig.SecretMapping{env(nil)}}, base(), []string{"db"}, false},
		"empty variable":     {&dsoConfig.Config{Secrets: []dsoConfig.SecretMapping{env(map[string]string{"k": ""})}}, base(), []string{"db"}, false},
		"ambiguous variable": {&dsoConfig.Config{Secrets: []dsoConfig.SecretMapping{env(map[string]string{"k": "A", "j": "A"})}}, base(), []string{"db"}, false},
		"duplicate secret":   {&dsoConfig.Config{Secrets: []dsoConfig.SecretMapping{mapped, mapped}}, base(), []string{"db"}, false},
		"shared file path": {&dsoConfig.Config{Secrets: []dsoConfig.SecretMapping{file("a", "/run/s"), file("b", "/run/s")}},
			base(), []string{"a", "b"}, false},
		"file without path": {&dsoConfig.Config{Secrets: []dsoConfig.SecretMapping{file("a", "")}}, base(), []string{"a"}, false},
		"anonymous volume":  {&dsoConfig.Config{Secrets: []dsoConfig.SecretMapping{mapped}}, anonymous, []string{"db"}, false},
		"no identity":       {&dsoConfig.Config{Secrets: []dsoConfig.SecretMapping{mapped}}, noIdentity, []string{"db"}, false},
	} {
		err := (&ReloaderController{Config: c.cfg}).composeReplaceable(&TargetContainer{Secrets: c.secrets}, c.in)
		if (err == nil) != c.ok || (err != nil && !errors.Is(err, ErrComposeNotReplaceable)) {
			t.Error(name, err)
		}
	}
}
