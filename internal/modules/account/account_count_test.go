package account

import (
	"reflect"
	"strings"
	"testing"
)

func TestAccountCountFilter(t *testing.T) {
	tests := map[string]struct {
		product, variant string
		wantSQL          []string
		wantArgs         []interface{}
	}{
		"none":    {},
		"product": {product: "10", wantSQL: []string{"EXISTS", "pv.product_id = $1"}, wantArgs: []interface{}{int64(10)}},
		"variant": {variant: "20", wantSQL: []string{"a.product_variant_id = $1"}, wantArgs: []interface{}{int64(20)}},
		"both":    {product: "10", variant: "20", wantSQL: []string{"pv.product_id = $1", "a.product_variant_id = $2"}, wantArgs: []interface{}{int64(10), int64(20)}},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			gotSQL, gotArgs := accountCountFilter(tt.product, tt.variant, "tenant")
			for _, fragment := range tt.wantSQL {
				if !strings.Contains(gotSQL, fragment) {
					t.Fatalf("SQL %q does not contain %q", gotSQL, fragment)
				}
			}
			if !reflect.DeepEqual(gotArgs, tt.wantArgs) {
				t.Fatalf("args %#v, want %#v", gotArgs, tt.wantArgs)
			}
		})
	}
}
