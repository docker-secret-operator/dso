package observability

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestRuntimeSignals_UnknownOrMislabelledSamplesAreDropped(t *testing.T) {
	SetRuntimeSamplesFunc(func() []RuntimeSample {
		return []RuntimeSample{
			{Name: "dso_audit_state", Value: 2},
			{Name: "dso_audit_queue_depth", Labels: []string{"critical"}, Value: 3},
			{Name: "dso_audit_queue_depth", Value: 9},                             // missing label
			{Name: "dso_audit_state", Labels: []string{"incident-123"}, Value: 9}, // extra label
			{Name: "dso_made_up", Value: 1},
		}
	})
	defer SetRuntimeSamplesFunc(nil)
	if n := testutil.CollectAndCount(runtimeCollector{}); n != 2 {
		t.Fatal(n)
	}
}
