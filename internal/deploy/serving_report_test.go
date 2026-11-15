package deploy

import "testing"

// The slot count and context the controller shows come from the arguments the
// deployment starts the engine with, including the engine's one-slot default.
func TestDSGB10CapacityFromEngineArguments(t *testing.T) {
	for _, tc := range []struct {
		args           string
		slots, context int32
	}{
		{"--max-ctx 524288 --slots 12 --setenv DSGB10_BUDGET=1", 12, 524288},
		{"--max-ctx 1048576 --slots 16 --big-slots 4", 16, 1048576},
		{"--setenv DSGB10_BUDGET=1", 1, 0},
	} {
		if slots, context := dsgb10Capacity(tc.args); slots != tc.slots || context != tc.context {
			t.Errorf("%q: slots %d context %d, want %d and %d", tc.args, slots, context, tc.slots, tc.context)
		}
	}
}
