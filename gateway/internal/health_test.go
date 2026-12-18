package internal

import "testing"

func TestHealthStatus(t *testing.T) {
	if got := HealthStatus(); got != "ok" {
		t.Fatalf("expected ok, got %s", got)
	}
}
