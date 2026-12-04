package agent

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// Success needs every expected container delivered: one success never hides a missing, pending, failed or extra
// replica, and identities are the containers present now.
func TestAwaitInitialDeliveries_EveryExpectedContainer(t *testing.T) {
	bad := errors.New("synthetic delivery failure")
	unknown := errors.New("synthetic unknown outcome")
	for name, c := range map[string]struct {
		present   []string
		delivered map[string]error
		want      string // "" means success
	}{
		"all three":             {[]string{"a", "b", "c"}, map[string]error{"a": nil, "b": nil, "c": nil}, ""},
		"one failed":            {[]string{"a", "b", "c"}, map[string]error{"a": nil, "b": bad, "c": nil}, "synthetic delivery failure"},
		"one unknown":           {[]string{"a", "b", "c"}, map[string]error{"a": nil, "b": nil, "c": unknown}, "unknown outcome"},
		"one pending":           {[]string{"a", "b", "c"}, map[string]error{"a": nil, "b": nil}, "2 of 3"},
		"one never appears":     {[]string{"a", "b"}, map[string]error{"a": nil, "b": nil}, "2 of 3"},
		"identity changed":      {[]string{"a", "b", "d"}, map[string]error{"a": nil, "b": nil, "c": nil}, "2 of 3"},
		"scaled above":          {[]string{"a", "b", "c", "d"}, map[string]error{"a": nil, "b": nil, "c": nil, "d": nil}, "4 containers but 3"},
		"nothing was attempted": {[]string{"a", "b", "c"}, nil, "0 of 3"},
	} {
		t.Run(name, func(t *testing.T) {
			a := &Agent{lister: func(context.Context, string, string, bool) ([]string, error) { return c.present, nil }}
			for id, err := range c.delivered {
				a.recordDelivery("p", "web", id, err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
			defer cancel()
			err := a.AwaitInitialDeliveries(ctx, "p", map[string]int{"web": 3})
			if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
				t.Fatal(err)
			}
		})
	}
}

// A delivery that arrives while waiting completes the set.
func TestAwaitInitialDeliveries_WaitsForTheLastReplica(t *testing.T) {
	a := &Agent{lister: func(context.Context, string, string, bool) ([]string, error) { return []string{"a", "b"}, nil }}
	a.recordDelivery("p", "web", "a", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.AwaitInitialDeliveries(ctx, "p", map[string]int{"web": 2}) }()
	select {
	case err := <-done:
		t.Fatal("returned before the second replica was delivered:", err)
	case <-time.After(30 * time.Millisecond):
	}
	a.recordDelivery("p", "web", "b", nil)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// Delivery never extends beyond the approved count, and an unverifiable set delivers nothing.
func TestDeliveryScope_NeverExpands(t *testing.T) {
	n := []string{"a", "b"}
	var listErr error
	a := &Agent{lister: func(context.Context, string, string, bool) ([]string, error) { return n, listErr }}
	a.ExpectReplicas(map[string]int{"web": 2})
	if err := a.withinScope(context.Background(), "p", "web"); err != nil {
		t.Fatal(err)
	}
	n = []string{"a", "b", "c"}
	if a.withinScope(context.Background(), "p", "web") == nil {
		t.Fatal("scaling expanded the delivery scope")
	}
	listErr = errors.New("synthetic")
	if a.withinScope(context.Background(), "p", "web") == nil {
		t.Fatal("an unverifiable set was served")
	}
}
