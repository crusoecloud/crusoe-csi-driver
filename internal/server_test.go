//nolint:testpackage // nodeVolumeLimit is unexported; an internal test package is required to exercise it.
package internal

import (
	"testing"

	"github.com/crusoecloud/crusoe-csi-driver/internal/common"
)

// The platform accepts 15 persistent SSD data disks per VM plus the boot disk
// (cloud-core-gateway maxDataDiskAttachments, CRUSOE-118153).
func TestNodeVolumeLimit(t *testing.T) {
	t.Parallel()

	cases := []struct {
		diskType common.DiskType
		want     int64
	}{
		{diskType: common.DiskTypeSSD, want: 15},
		{diskType: common.DiskTypeFS, want: 4},
	}

	for _, tc := range cases {
		t.Run(string(tc.diskType), func(t *testing.T) {
			t.Parallel()

			if got := nodeVolumeLimit(tc.diskType); got != tc.want {
				t.Errorf("nodeVolumeLimit(%q) = %d, want %d", tc.diskType, got, tc.want)
			}
		})
	}
}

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
