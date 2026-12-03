package watcher

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/docker-secret-operator/dso/internal/rotation"
	"github.com/docker/docker/api/types/container"
)

func TestComposeIdentity_StaleSnapshotIsRefusedAndConfigurationPreserved(t *testing.T) {
	snapshot := minimalInspect("app", "c1")
	snapshot.Image = "sha256:original"
	snapshot.Config.Image = "app:latest"
	snapshot.Config.Labels = map[string]string{composeProjectLabel: "p"}
	snapshot.Config.User = "1000"
	current := snapshot
	serve := func() *ReloaderController {
		body, _ := json.Marshal(current)
		return newMockController(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { writeInspect(w, body) }))
	}
	target := &TargetContainer{ID: "c1"}
	if err := serve().unchangedSince(context.Background(), target, snapshot); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*container.InspectResponse){
		"another container": func(in *container.InspectResponse) {
			b := *in.ContainerJSONBase
			b.ID = "c2"
			in.ContainerJSONBase = &b
		},
		"image": func(in *container.InspectResponse) {
			b := *in.ContainerJSONBase
			b.Image = "sha256:other"
			in.ContainerJSONBase = &b
		},
		"privileged": func(in *container.InspectResponse) {
			b := *in.ContainerJSONBase
			b.HostConfig = &container.HostConfig{Privileged: true}
			in.ContainerJSONBase = &b
		},
		"user": func(in *container.InspectResponse) { c := *in.Config; c.User = "0"; in.Config = &c },
	} {
		current = snapshot
		change(&current)
		if err := serve().unchangedSince(context.Background(), target, snapshot); !errors.Is(err, ErrContainerChanged) {
			t.Error(name, err)
		}
	}
	cfg := cloneContainerConfig(snapshot.Config)
	rotation.PinComposeImage(cfg, snapshot)
	if cfg.Image != "sha256:original" || cfg.User != "1000" || cfg.Labels[composeProjectLabel] != "p" {
		t.Fatalf("%+v", cfg)
	}
}
