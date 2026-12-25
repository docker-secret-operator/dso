package proxy

import (
	"testing"
	"time"

	"go.uber.org/zap"
)

func nextAddr(t *testing.T, m *Manager, port int) string {
	t.Helper()
	b, err := m.router.NextFor(port)
	if err != nil {
		t.Fatal(err)
	}
	return b.Addr
}

// Each host port is its own pool, with its own container port.
func TestPortsDoNotShareBackends(t *testing.T) {
	m := NewManager(zap.NewNop())
	defer func() { _ = m.Stop(time.Second) }()
	for _, r := range []struct {
		id, ip          string
		host, container int
	}{{"web", "10.0.0.1", 8080, 80}, {"web", "10.0.0.1", 8443, 443}, {"db", "10.0.0.2", 5432, 5432}} {
		if err := m.RegisterContainer(r.id, r.ip, r.host, r.container); err != nil {
			t.Fatal(err)
		}
	}
	check := func(webIP string) {
		t.Helper()
		for i := 0; i < 4; i++ {
			for port, want := range map[int]string{8080: webIP + ":80", 8443: webIP + ":443", 5432: "10.0.0.2:5432"} {
				if got := nextAddr(t, m, port); got != want {
					t.Fatalf("port %d routed to %s, want %s", port, got, want)
				}
			}
		}
	}
	check("10.0.0.1")
	if err := m.SwapBackend("web", "web2", "10.0.0.3", 80, 8080); err != nil {
		t.Fatal(err)
	}
	check("10.0.0.3")
	if err := m.RevertSwap("web", "web2", "10.0.0.1", 80); err != nil {
		t.Fatal(err)
	}
	check("10.0.0.1")
}
