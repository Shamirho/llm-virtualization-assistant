package audit

import (
	"bytes"
	"strings"
	"testing"
)

func TestAuditLogger_MasksSecrets(t *testing.T) {
	var buf bytes.Buffer
	l := NewWriterLogger(&buf)

	err := l.Log(Record{
		RequestID: "req-1",
		Actor:     "amirho",
		Provider:  "proxmox",
		Op:        "clone_vm",
		Status:    "succeeded",
		Params: map[string]any{
			"name":         "t-vm-01",
			"api_token":    "super-secret-token",
			"nested":       map[string]any{"esxi_password": "my-real-password", "cpu": 1},
			"auth_headers": map[string]any{"Authorization": "Bearer xyz"},
		},
		DurationMS: 42,
	})
	if err != nil {
		t.Fatalf("Log failed: %v", err)
	}

	line := buf.String()
	for _, forbidden := range []string{"super-secret-token", "my-real-password", "Bearer xyz"} {
		if strings.Contains(line, forbidden) {
			t.Fatalf("audit log leaked secret %q: %s", forbidden, line)
		}
	}
	if !strings.Contains(line, "[REDACTED]") || !strings.Contains(line, "t-vm-01") {
		t.Fatalf("unexpected audit line: %s", line)
	}
}