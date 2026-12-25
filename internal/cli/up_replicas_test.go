package cli

import (
	"testing"

	"github.com/docker-secret-operator/dso/internal/resolver"
	"gopkg.in/yaml.v3"
)

func TestExpectedReplicas(t *testing.T) {
	seed := &resolver.AgentSeed{Services: map[string]resolver.ServiceSecrets{
		"web": {FileSecrets: map[string]string{"/run/secrets/dso/f": "h"}}, "db": {}}}
	for name, c := range map[string]struct {
		yaml string
		args []string
		want int // -1: refused
	}{
		"default":         {"{}", nil, 1},
		"deploy replicas": {"{deploy: {replicas: 3}}", nil, 3},
		"scale key":       {"{scale: 2}", nil, 2},
		"scale argument":  {"{deploy: {replicas: 3}}", []string{"up", "--scale", "web=5"}, 5},
		"scale= argument": {"{}", []string{"--scale=web=2"}, 2},
		"interpolated":    {"{deploy: {replicas: \"${N}\"}}", nil, -1},
		"global":          {"{deploy: {mode: global}}", nil, -1},
		"profile":         {"{profiles: [x]}", nil, -1},
		"extends":         {"{extends: {service: base}}", nil, -1},
		"bad scale":       {"{}", []string{"--scale", "web=x"}, -1},
	} {
		var root yaml.Node
		if err := yaml.Unmarshal([]byte("services:\n  web: "+c.yaml+"\n  db: {}\n"), &root); err != nil {
			t.Fatal(name, err)
		}
		got, err := expectedReplicas(&root, seed, c.args)
		if c.want < 0 {
			if err == nil {
				t.Error(name, "accepted", got)
			}
		} else if err != nil || got["web"] != c.want || len(got) != 1 {
			t.Error(name, got, err)
		}
	}
}
