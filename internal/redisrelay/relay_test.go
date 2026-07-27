package redisrelay

import "testing"

func TestEmailEventName(t *testing.T) {
	tests := []struct {
		name         string
		tenantID     string
		emailAddress string
		context      string
		want         string
	}{
		{
			name:         "preserves context and scopes by tenant",
			tenantID:     "tenant_123",
			emailAddress: "Info@Netflix.COM",
			context:      "netflixOtp",
			want:         "tenant_123:info_netflix_com:netflixOtp",
		},
		{
			name:         "preserves legacy processing event name",
			tenantID:     "tenant_123",
			emailAddress: "alerts@example.com",
			want:         "alerts_example_com",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := EmailEventName(tt.tenantID, tt.emailAddress, tt.context); got != tt.want {
				t.Fatalf("EmailEventName() = %q, want %q", got, tt.want)
			}
		})
	}
}
