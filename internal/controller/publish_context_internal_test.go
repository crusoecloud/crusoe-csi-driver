package controller

import (
	"encoding/json"
	"reflect"
	"testing"

	crusoeapi "github.com/crusoecloud/client-go/swagger/v1alpha5"

	"github.com/crusoecloud/crusoe-csi-driver/internal/common"
)

// attachResult returns a succeeded operation whose result is the given JSON VM,
// decoded the way client-go hands it back: untyped, behind *interface{}.
func attachResult(t *testing.T, vmJSON string) *crusoeapi.Operation {
	t.Helper()

	var result interface{}
	if err := json.Unmarshal([]byte(vmJSON), &result); err != nil {
		t.Fatalf("bad test JSON: %v", err)
	}

	return &crusoeapi.Operation{State: "SUCCEEDED", Result: &result}
}

func TestNFSPublishContext(t *testing.T) {
	t.Parallel()

	tests := []struct {
		op   *crusoeapi.Operation
		want map[string]string
		name string
	}{
		{
			name: "shared volume with all fields",
			op: attachResult(t, `{"id":"vm-1","disks":[
				{"id":"os-disk","attachment_type":"os"},
				{"id":"vol-1","attachment_type":"data","dns_name":"nfs.example.com",
				 "vips":["10.0.0.1","10.0.0.8"],"mount_spec":{"options":["vers=3","nconnect=8"]}}]}`),
			want: map[string]string{
				common.PublishContextNFSDNSNameKey:      "nfs.example.com",
				common.PublishContextNFSVIPsKey:         "10.0.0.1,10.0.0.8",
				common.PublishContextNFSMountOptionsKey: `["vers=3","nconnect=8"]`,
			},
		},
		{
			name: "shared volume without mount_spec",
			op: attachResult(t, `{"disks":[
				{"id":"vol-1","vips":["10.0.0.1","10.0.0.8"]}]}`),
			want: map[string]string{
				common.PublishContextNFSVIPsKey: "10.0.0.1,10.0.0.8",
			},
		},
		{
			name: "disk without NFS fields (block disk or older API)",
			op:   attachResult(t, `{"disks":[{"id":"vol-1","attachment_type":"data"}]}`),
			want: nil,
		},
		{
			name: "volume not in the result",
			op:   attachResult(t, `{"disks":[{"id":"other","dns_name":"nfs.example.com"}]}`),
			want: nil,
		},
		{
			name: "result is not a VM",
			op:   attachResult(t, `{"disks":"not-a-list"}`),
			want: nil,
		},
		{
			name: "no result",
			op:   &crusoeapi.Operation{State: "SUCCEEDED"},
			want: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := nfsPublishContext(tt.op, "vol-1")
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("nfsPublishContext() = %v, want %v", got, tt.want)
			}
		})
	}
}
