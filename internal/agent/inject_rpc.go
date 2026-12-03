package agent

import (
	"context"
	"path"
	"time"
	"unicode/utf8"

	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/internal/injector"
	"github.com/docker-secret-operator/dso/pkg/api"
)

// maxInjectedValue matches the vault's and the CLI's value bound.
const maxInjectedValue = 1 << 20

// injectSecret is the agent-mediated 'docker dso inject' (OD-D41). Nothing from the request is trusted: the
// destination is validated, the container is resolved once and pinned by its ID, it must be running with a
// tmpfs at the mount, and one delivery authorization names exactly that file and container. A failed write may
// have partly happened: it is reported uncertain and never retried.
func (s *AgentServer) injectSecret(req *api.InjectRequest, resp *api.InjectResponse, actor string) error {
	if err := injector.ValidateDestination(req.Mount, req.Name); err != nil {
		resp.Error = err.Error()
		return nil
	}
	if req.Container == "" || req.Value == "" || len(req.Value) > maxInjectedValue || !utf8.ValidString(req.Value) ||
		req.UID < 0 || req.GID < 0 {
		resp.Error = "invalid injection request"
		return nil
	}
	if s.Docker == nil {
		resp.Error = "the agent has no Docker client; nothing was written"
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	inspect, err := s.Docker.ContainerInspect(ctx, req.Container)
	if err != nil || inspect.ContainerJSONBase == nil || inspect.ID == "" {
		resp.Error = "cannot resolve the reference to exactly one container; nothing was written"
		return nil
	}
	if err := injector.CheckTarget(inspect, req.Mount); err != nil {
		resp.Error = "refusing to inject: " + err.Error()
		return nil
	}
	resp.ContainerID = inspect.ID
	dctx, grant, err := audit.BeginDelivery(ctx, audit.DeliverySpec{
		Actor: actor, Provider: "operator-supplied", Secrets: []string{path.Join(req.Mount, req.Name)}, Destination: inspect.ID})
	if err != nil {
		resp.Error = err.Error()
		return nil
	}
	state := audit.RotationUnknown
	defer func() { grant.Finish(state) }()
	if err := injector.InjectFilesWithOptions(dctx, s.Docker, inspect.ID, map[string]string{req.Name: req.Value}, req.UID, req.GID,
		injector.Options{Dir: req.Mount, RequireTmpfs: true}); err != nil {
		resp.Uncertain, resp.Error = true, err.Error()
		return nil
	}
	state = audit.RotationCommitted
	return nil
}
