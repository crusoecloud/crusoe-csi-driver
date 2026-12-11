package common_test

import (
	"reflect"
	"testing"

	"github.com/crusoecloud/crusoe-csi-driver/internal/common"
)

func TestNFSMountInfoPublishContextRoundTrip(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		info common.NFSMountInfo
	}{
		{
			name: "all fields",
			info: common.NFSMountInfo{
				DNSName:      "nfs.example.com",
				VIPs:         []string{"10.0.0.1", "10.0.0.8"},
				MountOptions: []string{"vers=3", "nconnect=8", "spread_reads"},
			},
		},
		{
			name: "no mount options",
			info: common.NFSMountInfo{DNSName: "nfs.example.com"},
		},
		{
			name: "only mount options",
			info: common.NFSMountInfo{MountOptions: []string{"vers=3"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			publishContext, err := tt.info.ToPublishContext()
			if err != nil {
				t.Fatalf("ToPublishContext() error: %v", err)
			}

			got, found, err := common.NFSMountInfoFromPublishContext(publishContext)
			if err != nil || !found {
				t.Fatalf("NFSMountInfoFromPublishContext() found=%v err=%v, want found and no error", found, err)
			}
			if !reflect.DeepEqual(got, tt.info) {
				t.Fatalf("round trip = %+v, want %+v", got, tt.info)
			}
		})
	}
}

func TestNFSMountInfoToPublishContextEmpty(t *testing.T) {
	t.Parallel()

	got, err := (&common.NFSMountInfo{}).ToPublishContext()
	if err != nil || got != nil {
		t.Fatalf("ToPublishContext() = %v, %v; want nil, nil", got, err)
	}
}

func TestNFSMountInfoFromPublishContext(t *testing.T) {
	t.Parallel()

	tests := []struct {
		publishContext map[string]string
		name           string
		want           common.NFSMountInfo
		wantFound      bool
		wantErr        bool
	}{
		{
			name:           "nil context",
			publishContext: nil,
		},
		{
			name:           "only unrelated keys",
			publishContext: map[string]string{"devicePath": "/dev/vdb"},
		},
		{
			name: "undecodable options keep DNS name and VIPs",
			publishContext: map[string]string{
				common.PublishContextNFSDNSNameKey:      "nfs.example.com",
				common.PublishContextNFSVIPsKey:         "10.0.0.1,10.0.0.8",
				common.PublishContextNFSMountOptionsKey: "vers=3,nconnect=8",
			},
			want: common.NFSMountInfo{
				DNSName: "nfs.example.com",
				VIPs:    []string{"10.0.0.1", "10.0.0.8"},
			},
			wantFound: true,
			wantErr:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, found, err := common.NFSMountInfoFromPublishContext(tt.publishContext)
			if found != tt.wantFound || (err != nil) != tt.wantErr {
				t.Fatalf("found=%v err=%v, want found=%v wantErr=%v", found, err, tt.wantFound, tt.wantErr)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("info = %+v, want %+v", got, tt.want)
			}
		})
	}
}
