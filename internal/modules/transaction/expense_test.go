package transaction

import "testing"

func TestExpenseOrderByClause(t *testing.T) {
	tests := map[string]struct {
		field, direction, want string
	}{
		"default":           {want: "ex.created_at DESC, ex.id DESC"},
		"invalid":           {field: "type", direction: "asc", want: "ex.created_at DESC, ex.id DESC"},
		"oldest":            {field: "created_at", direction: "asc", want: "ex.created_at ASC, ex.id ASC"},
		"highest":           {field: "amount", direction: "desc", want: "ex.amount DESC, ex.created_at DESC, ex.id DESC"},
		"lowest":            {field: "amount", direction: "asc", want: "ex.amount ASC, ex.created_at DESC, ex.id DESC"},
		"invalid direction": {field: "amount", direction: "sideways", want: "ex.amount ASC, ex.created_at DESC, ex.id DESC"},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := expenseOrderByClause(tt.field, tt.direction); got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}
