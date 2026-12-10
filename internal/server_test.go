//nolint:testpackage // metricsPort and its env key are unexported
package internal

import "testing"

// metricsPort is the only place the driver decides whether to serve metrics, so each branch is
// covered: unset means off, a usable value is used, and anything unusable means off rather than a
// bind to a nonsense port.
func TestMetricsPort(t *testing.T) {
	cases := []struct {
		name  string
		value string
		want  int
	}{
		{"unset", "", 0},
		{"valid", "29654", 29654},
		{"not a number", "twenty", 0},
		{"zero", "0", 0},
		{"negative", "-1", 0},
		{"above the port range", "70000", 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(metricsPortEnvKey, tc.value)

			if got := metricsPort(); got != tc.want {
				t.Errorf("metricsPort() with %s=%q = %d, want %d", metricsPortEnvKey, tc.value, got, tc.want)
			}
		})
	}
}
