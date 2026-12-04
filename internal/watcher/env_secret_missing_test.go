package watcher

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	dsoConfig "github.com/docker-secret-operator/dso/pkg/config"
)

func TestMergeRequiredEnv_MissingOrEmptyValueIsRefused(t *testing.T) {
	mappings := map[string]string{"password": "APP_PASSWORD"}
	for name, data := range map[string]map[string]string{
		"no cache entry": nil, "other key": {"user": "u"}, "empty": {"password": ""}, "empty override": {"APP_PASSWORD": "", "password": "x"},
	} {
		envs := map[string]string{}
		if err := mergeRequiredEnv(envs, "db", mappings, data); !errors.Is(err, ErrEnvSecretUnavailable) || len(envs) != 0 {
			t.Error(name, err, envs)
		}
	}
	for _, data := range []map[string]string{{"password": "v"}, {"APP_PASSWORD": "v"}} {
		envs := map[string]string{}
		if err := mergeRequiredEnv(envs, "db", mappings, data); err != nil || envs["APP_PASSWORD"] != "v" {
			t.Error(err, envs)
		}
	}
}

// OD-D33 through the real entry point: with the required environment secret absent, neither strategy
// renames, creates, stops or removes anything.
func TestTriggerReload_MissingEnvSecretLeavesTheOriginalUntouched(t *testing.T) {
	for _, strategy := range []string{"restart", "rolling"} {
		t.Run(strategy, func(t *testing.T) {
			inspect := minimalInspect("myapp", "container-1")
			inspect.Config.Env = []string{"APP_PASSWORD=old"}
			inspect.Config.Labels = map[string]string{}
			body, _ := json.Marshal(inspect)
			var mu sync.Mutex
			var changes []string
			rc := newMockController(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet && r.Method != http.MethodHead {
					mu.Lock()
					changes = append(changes, r.Method+" "+r.URL.Path)
					mu.Unlock()
				}
				w.Header().Set("Content-Type", "application/json")
				if strings.Contains(r.URL.Path, "/containers/container-1/json") {
					_, _ = w.Write(body)
					return
				}
				w.WriteHeader(http.StatusNotFound)
			}))
			rc.Cache = &fakeSecretCache{data: map[string]map[string]string{}}
			rc.Config = &dsoConfig.Config{
				Providers: map[string]dsoConfig.ProviderConfig{"vault": {}},
				Secrets: []dsoConfig.SecretMapping{{Name: "db", Provider: "vault",
					Inject: dsoConfig.InjectionConfig{Type: "env"}, Mappings: map[string]string{"password": "APP_PASSWORD"}}},
			}
			rc.Targets.Store("container-1", &TargetContainer{ID: "container-1", Strategy: strategy, Secrets: []string{"db"}})
			done := make(chan error, 1)
			err := rc.TriggerReload(context.Background(), "db", func(e error) { done <- e })
			if err == nil {
				select {
				case err = <-done:
				case <-time.After(5 * time.Second):
					t.Fatal("no completion")
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if !errors.Is(err, ErrEnvSecretUnavailable) || len(changes) != 0 {
				t.Fatalf("err=%v daemon changes=%v", err, changes)
			}
		})
	}
}
