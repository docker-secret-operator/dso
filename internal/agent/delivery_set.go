package agent

// Initial delivery accounting for local 'up' (OD-D51): success means every expected initial container of every
// service that needs file secrets received them. Delivery never extends beyond the approved replica count, and
// nothing here covers containers created after the command ends.

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
)

// containerLister returns the IDs of one service's containers; running limits it to running ones.
type containerLister func(ctx context.Context, project, service string, running bool) ([]string, error)

func (a *Agent) listService(ctx context.Context, project, service string, running bool) ([]string, error) {
	if a.lister != nil {
		return a.lister(ctx, project, service, running)
	}
	if a.docker == nil {
		return nil, errors.New("no Docker client")
	}
	list, err := a.docker.ContainerList(ctx, container.ListOptions{All: !running, Filters: filters.NewArgs(
		filters.Arg("label", "com.docker.compose.project="+project),
		filters.Arg("label", "com.docker.compose.service="+service),
		filters.Arg("label", "com.docker.compose.oneoff=False"))})
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(list))
	for _, c := range list {
		ids = append(ids, c.ID)
	}
	return ids, nil
}

// ExpectReplicas fixes how many containers of each service this delivery agent may serve. Call it before Start.
func (a *Agent) ExpectReplicas(expected map[string]int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.expected = expected
}

// withinScope reports whether delivering to a newly started container stays inside the approved count. It fails
// closed: a service that cannot be listed, or has more running containers than approved, gets nothing more.
func (a *Agent) withinScope(ctx context.Context, project, service string) error {
	a.mu.Lock()
	limit, limited := a.expected[service]
	a.mu.Unlock()
	if !limited {
		return nil
	}
	ids, err := a.listService(ctx, project, service, true)
	if err != nil {
		return fmt.Errorf("the containers of service %q could not be verified: %w", service, err)
	}
	if len(ids) > limit {
		return fmt.Errorf("service %q has %d running containers but %d were approved; scaling needs a new 'up'", service, len(ids), limit)
	}
	return nil
}

func (a *Agent) recordDelivery(project, service, containerID string, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.delivered == nil {
		a.delivered = map[string]map[string]error{}
	}
	key := project + "/" + service
	if a.delivered[key] == nil {
		a.delivered[key] = map[string]error{}
	}
	a.delivered[key][containerID] = err
	if a.deliveryDone != nil {
		close(a.deliveryDone)
		a.deliveryDone = nil
	}
}

// AwaitInitialDeliveries waits until each service has exactly its expected number of containers and every one of
// them has a successful delivery. Any failed or unknown delivery fails it; so does an extra container, and so
// does ctx ending with containers or deliveries still missing. Containers are matched by their current IDs.
func (a *Agent) AwaitInitialDeliveries(ctx context.Context, project string, expected map[string]int) error {
	services := make([]string, 0, len(expected))
	for s := range expected {
		services = append(services, s)
	}
	sort.Strings(services)
	for {
		a.mu.Lock()
		if a.deliveryDone == nil {
			a.deliveryDone = make(chan struct{})
		}
		wake := a.deliveryDone
		a.mu.Unlock()

		var pending []string
		for _, s := range services {
			ids, listErr := a.listService(ctx, project, s, false)
			a.mu.Lock()
			results := a.delivered[project+"/"+s]
			var failure error
			delivered := 0
			for _, result := range results {
				if result != nil {
					failure = result
				}
			}
			for _, id := range ids {
				if result, ok := results[id]; ok && result == nil {
					delivered++
				}
			}
			a.mu.Unlock()
			switch {
			case failure != nil:
				return fmt.Errorf("file secrets of service %q were not delivered (check the container before retrying): %w", s, failure)
			case listErr != nil:
				pending = append(pending, fmt.Sprintf("%s (containers could not be listed)", s))
			case len(ids) > expected[s]:
				return fmt.Errorf("incomplete: service %q has %d containers but %d were expected; the extra ones are outside this command", s, len(ids), expected[s])
			case len(ids) < expected[s] || delivered < expected[s]:
				pending = append(pending, fmt.Sprintf("%s (%d of %d expected containers delivered, %d present)", s, delivered, expected[s], len(ids)))
			}
		}
		if len(pending) == 0 {
			return nil
		}
		select {
		case <-wake:
		case <-time.After(250 * time.Millisecond):
		case <-ctx.Done():
			return fmt.Errorf("incomplete: file delivery was not observed for %s; those containers may have no secrets", strings.Join(pending, ", "))
		}
	}
}
