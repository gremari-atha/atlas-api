package scheduler

import (
	"encoding/json"
	"testing"
)

func TestEmailAggTaskPayloadsAreFlat(t *testing.T) {
	tests := []struct {
		name     string
		newTask  func() ([]byte, string, error)
		wantType string
	}{
		{
			name: "disconnect",
			newTask: func() ([]byte, string, error) {
				task, err := NewEmailDisconnectTask(EmailDisconnectPayload{
					TenantID:       "tenant_123",
					EmailAccountID: "account_123",
					RequestedBy:    "admin",
				})
				if err != nil {
					return nil, "", err
				}
				return task.Payload(), task.Type(), nil
			},
			wantType: TypeEmailDisconnect,
		},
		{
			name: "health check",
			newTask: func() ([]byte, string, error) {
				task, err := NewEmailHealthCheckTask(EmailHealthCheckPayload{
					TenantID:       "tenant_123",
					EmailAccountID: "account_123",
					RequestedBy:    "admin",
				})
				if err != nil {
					return nil, "", err
				}
				return task.Payload(), task.Type(), nil
			},
			wantType: TypeEmailHealthCheck,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payload, taskType, err := tt.newTask()
			if err != nil {
				t.Fatal(err)
			}
			if taskType != tt.wantType {
				t.Fatalf("task type = %q, want %q", taskType, tt.wantType)
			}

			var decoded map[string]any
			if err := json.Unmarshal(payload, &decoded); err != nil {
				t.Fatalf("unmarshal payload: %v", err)
			}
			if len(decoded) != 3 {
				t.Fatalf("payload fields = %v, want exactly three flat fields", decoded)
			}
			if decoded["tenant_id"] != "tenant_123" || decoded["email_account_id"] != "account_123" || decoded["requested_by"] != "admin" {
				t.Fatalf("unexpected payload: %v", decoded)
			}
			if _, wrapped := decoded["data"]; wrapped {
				t.Fatalf("payload must not contain data wrapper: %v", decoded)
			}
		})
	}
}
