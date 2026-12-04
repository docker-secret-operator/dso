package watcher

import (
	dsoConfig "github.com/docker-secret-operator/dso/pkg/config"
	"github.com/docker/docker/api/types/container"
)

// withComposeMappings configures each secret as a directly mapped environment secret with a cached value, the
// supported Compose consumption contract; composeEnv gives a container the matching variables.
func withComposeMappings(r *ReloaderController, secrets ...string) {
	cfg := &dsoConfig.Config{Providers: map[string]dsoConfig.ProviderConfig{"vault": {}}}
	cache := &fakeSecretCache{data: map[string]map[string]string{}}
	for _, s := range secrets {
		cfg.Secrets = append(cfg.Secrets, dsoConfig.SecretMapping{Name: s, Provider: "vault",
			Inject: dsoConfig.InjectionConfig{Type: "env"}, Mappings: map[string]string{"value": "ENV_" + s}})
		cache.data["vault:"+s] = map[string]string{"value": "new-" + s}
	}
	r.Config, r.Cache = cfg, cache
}

func composeEnv(in *container.InspectResponse, secrets ...string) {
	for _, s := range secrets {
		in.Config.Env = append(in.Config.Env, "ENV_"+s+"=previous-"+s)
	}
}
