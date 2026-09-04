package product

import "testing"

func TestProductOrderByClause(t *testing.T) {
	tests := map[string]struct {
		field, direction, prefix, want string
	}{
		"default":           {want: "created_at DESC, id DESC"},
		"invalid":           {field: "platform", direction: "asc", want: "created_at DESC, id DESC"},
		"created ascending": {field: "created_at", direction: "asc", want: "created_at ASC, id ASC"},
		"name descending":   {field: "name", direction: "desc", want: "name DESC, id DESC"},
		"invalid direction": {field: "name", direction: "sideways", want: "name ASC, id ASC"},
		"platform prefix":   {field: "created_at", direction: "desc", prefix: "pp.", want: "pp.created_at DESC, pp.id DESC"},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := productOrderByClause(tt.field, tt.direction, tt.prefix); got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}
