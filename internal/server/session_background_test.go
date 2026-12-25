package server

import (
	"net/http/httptest"
	"testing"

	"github.com/docker-secret-operator/dso/internal/webuiauth"
)

func TestBackgroundRequestsDoNotCountAsActivity(t *testing.T) {
	r := httptest.NewRequest("GET", "/api/logs", nil)
	if webuiauth.IsBackground(r) {
		t.Fatal("a plain request is activity")
	}
	r.Header.Set("X-DSO-Background", "1")
	if !webuiauth.IsBackground(r) {
		t.Fatal("a marked poll is not activity")
	}
	if !webuiauth.IsBackground(httptest.NewRequest("GET", "/api/events/ws", nil)) {
		t.Fatal("a reconnecting live feed is not activity")
	}
}
