package email

import "testing"

func TestEmailOrderByClause(t *testing.T) {
	tests := map[string]struct {
		field, direction, want string
	}{
		"default":           {want: "e.created_at DESC, e.id DESC"},
		"invalid":           {field: "status", want: "e.created_at DESC, e.id DESC"},
		"created ascending": {field: "created_at", direction: "asc", want: "e.created_at ASC, e.id ASC"},
		"email descending":  {field: "email", direction: "desc", want: "e.email DESC, e.id DESC"},
		"invalid direction": {field: "email", direction: "sideways", want: "e.email ASC, e.id ASC"},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := emailOrderByClause(tt.field, tt.direction); got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}
