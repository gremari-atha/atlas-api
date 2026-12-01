package accountselection

import "testing"

func TestDefaultMethod(t *testing.T) {
	for _, method := range []string{"", FillFirst, RoundRobin} {
		want := method
		if want == "" {
			want = FillFirst
		}
		if got := DefaultMethod(method); got != want {
			t.Errorf("DefaultMethod(%q) = %q, want %q", method, got, want)
		}
	}
}
