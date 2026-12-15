//nolint:testpackage // supportsFS is unexported; an internal test package is required to exercise it.
package fs

import (
	"errors"
	"reflect"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	crusoeapi "github.com/crusoecloud/client-go/swagger/v1alpha5"

	"github.com/crusoecloud/crusoe-csi-driver/internal/common"
)

func TestSupportsFS(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		instanceType string
		want         bool
	}{
		// Any well-formed instance type supports shared FS over NFS, regardless
		// of SKU or slice count. region-coordinator remains the enforcement
		// boundary for virtiofs projects (CRUSOE-67560).

		// CPU instances.
		{name: "c1a", instanceType: "c1a.16x", want: true},
		{name: "s1a", instanceType: "s1a.8x", want: true},
		{name: "c2a", instanceType: "c2a.4x", want: true},
		{name: "s2a", instanceType: "s2a.2x", want: true},

		// L40s — any slice count, including sub-full-node (the CRUSOE-67560 case).
		{name: "l40s full node 10x", instanceType: "l40s-48gb.10x", want: true},
		{name: "l40s single slice 1x", instanceType: "l40s-48gb.1x", want: true},
		{name: "l40s partial 5x", instanceType: "l40s-48gb.5x", want: true},

		// GB200 — full node and partial both supported now.
		{name: "gb200 full node 4x", instanceType: "gb200-186gb-nvl.4x", want: true},
		{name: "gb200 partial 1x", instanceType: "gb200-186gb-nvl.1x", want: true},

		// Other GPU SKUs — full node and partial both supported now.
		{name: "other gpu full node 8x", instanceType: "h100-80gb.8x", want: true},
		{name: "other gpu partial 1x", instanceType: "h100-80gb.1x", want: true},

		// Malformed type strings (not exactly two dot-separated segments) are the
		// only inputs that are rejected.
		{name: "missing slice segment", instanceType: "l40s-48gb", want: false},
		{name: "too many segments", instanceType: "l40s-48gb.10x.foo", want: false},
		{name: "empty", instanceType: "", want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			instance := &crusoeapi.InstanceV1Alpha5{Type_: tc.instanceType}
			if got := supportsFS(instance); got != tc.want {
				t.Errorf("supportsFS(%q) = %v, want %v", tc.instanceType, got, tc.want)
			}
		})
	}
}

func TestValidateNFSMountOptions(t *testing.T) {
	t.Parallel()

	cases := []struct {
		wantErr error
		name    string
		opts    []string
	}{
		{name: "valid", opts: []string{"vers=3", "nconnect=8", "spread_reads"}},
		{name: "empty list", opts: []string{}, wantErr: errNoNFSMountOptions},
		{name: "empty option", opts: []string{"vers=3", ""}, wantErr: errMalformedNFSMountOption},
		{name: "comma smuggles a second option", opts: []string{"vers=3,sec=none"}, wantErr: errMalformedNFSMountOption},
		{name: "whitespace", opts: []string{"vers= 3"}, wantErr: errMalformedNFSMountOption},
		{name: "remoteports is driver-owned", opts: []string{"remoteports=dns"}, wantErr: errDriverOwnedNFSMountOption},
		{name: "ro is driver-owned", opts: []string{"vers=3", "ro"}, wantErr: errDriverOwnedNFSMountOption},
		{name: "rw is driver-owned, any case", opts: []string{"RW"}, wantErr: errDriverOwnedNFSMountOption},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := validateNFSMountOptions(tc.opts)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("validateNFSMountOptions(%q) = %v, want %v", tc.opts, err, tc.wantErr)
			}
		})
	}
}

func TestGetNFSMountOpts(t *testing.T) {
	t.Parallel()

	got := getNFSMountOpts(nil, "10.0.0.1-10.0.0.8")
	want := []string{"vers=3", "nconnect=16", "spread_reads", "spread_writes", "remoteports=10.0.0.1-10.0.0.8"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("defaults: got %v, want %v", got, want)
	}

	diskOptions := []string{"vers=3", "nconnect=8"}
	got = getNFSMountOpts(diskOptions, "dns")
	want = []string{"vers=3", "nconnect=8", "remoteports=dns"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("disk options: got %v, want %v", got, want)
	}
	if !reflect.DeepEqual(diskOptions, []string{"vers=3", "nconnect=8"}) {
		t.Errorf("caller's options were modified: %v", diskOptions)
	}

	got = getNFSMountOpts(diskOptions, "")
	if !reflect.DeepEqual(got, diskOptions) {
		t.Errorf("no remoteports: got %v, want %v", got, diskOptions)
	}
}

func TestGetValidMountOptions(t *testing.T) {
	t.Parallel()

	cases := []struct {
		mountInfo *common.NFSMountInfo
		name      string
		want      []string
	}{
		{name: "no publish context", mountInfo: nil, want: nil},
		{name: "no options", mountInfo: &common.NFSMountInfo{DNSName: "nfs.example.com"}, want: nil},
		{
			name:      "valid options",
			mountInfo: &common.NFSMountInfo{MountOptions: []string{"vers=3", "nconnect=8"}},
			want:      []string{"vers=3", "nconnect=8"},
		},
		{
			name:      "invalid options fall back to defaults",
			mountInfo: &common.NFSMountInfo{MountOptions: []string{"vers=3", "remoteports=dns"}},
			want:      nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := getValidMountOptions("vol-1", tc.mountInfo); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("getValidMountOptions() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestParsePublishContextMountInfo(t *testing.T) {
	t.Parallel()

	if got := parsePublishContextMountInfo(&csi.NodePublishVolumeRequest{VolumeId: "vol-1"}); got != nil {
		t.Errorf("empty publish context: got %+v, want nil", got)
	}

	got := parsePublishContextMountInfo(&csi.NodePublishVolumeRequest{
		VolumeId: "vol-1",
		PublishContext: map[string]string{
			common.PublishContextNFSVIPsKey:         "10.0.0.1,10.0.0.8",
			common.PublishContextNFSMountOptionsKey: "not-json",
		},
	})
	want := &common.NFSMountInfo{VIPs: []string{"10.0.0.1", "10.0.0.8"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("undecodable options: got %+v, want %+v (VIPs kept, default options)", got, want)
	}
}
