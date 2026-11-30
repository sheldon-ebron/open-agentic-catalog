// Exact numeric readback for callers interpreting JSON numbers as byte counts.
package jsondoc

import (
	"math"
	"testing"
)

func TestUint64ExactValue(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		raw  string
		want uint64
	}{
		{" 1.10e2 ", 110},
		{"9007199254740993.0", 9007199254740993},
		{"1844674407370955161500e-2", math.MaxUint64},
		{"-0.000e9999999999999999999999", 0},
	} {
		if got, ok := Uint64([]byte(tc.raw)); !ok || got != tc.want {
			t.Errorf("Uint64(%q)=%d,%t, want %d", tc.raw, got, ok, tc.want)
		}
	}
}
