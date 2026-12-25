package agent

import (
	"context"
	"path/filepath"
	"testing"

	"go.uber.org/zap"
)

func TestStartSocketServer_RequiresTheModeGate(t *testing.T) {
	srv, shutdown, err := StartSocketServer(context.Background(), filepath.Join(t.TempDir(), "s"), nil, nil, zap.NewNop(), nil, nil)
	if err == nil {
		shutdown()
		t.Fatalf("an ungated IPC server started: %+v", srv)
	}
}
