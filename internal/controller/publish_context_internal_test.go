package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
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

// controllerAPIServer answers ListInstances with a VM that has attachedDiskIDs,
// the attach call with a succeeded operation whose result is attachResult, and
// ListDisks with listDisksDisk (a JSON disk; an empty string fails the call).
// It counts attach and ListDisks calls.
func controllerAPIServer(
	t *testing.T, attachedDiskIDs []string, attachResult, listDisksDisk string, attachHits, listDisksHits *int32,
) *httptest.Server {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var body interface{}
		switch {
		case strings.HasSuffix(r.URL.Path, "/attach-disks"):
			atomic.AddInt32(attachHits, 1)
			var result interface{}
			if err := json.Unmarshal([]byte(attachResult), &result); err != nil {
				t.Errorf("bad test JSON: %v", err)
			}
			body = map[string]interface{}{"operation": map[string]interface{}{
				"operation_id": "op-1", "state": "SUCCEEDED", "result": result,
			}}
		case strings.HasSuffix(r.URL.Path, "/storage/disks"):
			atomic.AddInt32(listDisksHits, 1)
			if listDisksDisk == "" {
				w.WriteHeader(http.StatusInternalServerError)

				return
			}
			var disk interface{}
			if err := json.Unmarshal([]byte(listDisksDisk), &disk); err != nil {
				t.Errorf("bad test JSON: %v", err)
			}
			body = map[string]interface{}{"items": []interface{}{disk}}
		case strings.HasSuffix(r.URL.Path, "/compute/vms/instances"):
			disks := make([]map[string]string, 0, len(attachedDiskIDs))
			for _, id := range attachedDiskIDs {
				disks = append(disks, map[string]string{"id": id})
			}
			body = map[string]interface{}{"items": []interface{}{map[string]interface{}{"id": "vm-1", "disks": disks}}}
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)

			return
		}
		if err := json.NewEncoder(w).Encode(body); err != nil {
			t.Errorf("encode response: %v", err)
		}
	}))
	t.Cleanup(srv.Close)

	return srv
}

// publishVolume calls ControllerPublishVolume for vol-1 on vm-1 against srv.
func publishVolume(
	t *testing.T, srv *httptest.Server, diskType common.DiskType,
) *csi.ControllerPublishVolumeResponse {
	t.Helper()

	cfg := crusoeapi.NewConfiguration()
	cfg.BasePath = srv.URL
	cfg.HTTPClient = srv.Client()
	controller := &DefaultController{
		CrusoeClient: crusoeapi.NewAPIClient(cfg),
		HostInstance: &crusoeapi.InstanceV1Alpha5{ProjectId: "proj-1"},
		DiskType:     diskType,
	}

	resp, err := controller.ControllerPublishVolume(context.Background(), &csi.ControllerPublishVolumeRequest{
		VolumeId: "vol-1",
		NodeId:   "vm-1",
		VolumeCapability: &csi.VolumeCapability{
			AccessMode: &csi.VolumeCapability_AccessMode{
				Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
			},
		},
	})
	if err != nil {
		t.Fatalf("ControllerPublishVolume: %v", err)
	}

	return resp
}

func TestControllerPublishVolumePublishContext(t *testing.T) {
	t.Parallel()

	attachResult := `{"id":"vm-1","disks":[{"id":"vol-1","dns_name":"nfs.example.com",
		"vips":["10.0.0.1","10.0.0.8"],"mount_spec":{"options":["vers=3","nconnect=8"]}}]}`

	listDisksDisk := `{"id":"vol-1","dns_name":"nfs.example.com",
		"vips":["10.0.0.1","10.0.0.8"],"mount_spec":{"options":["vers=3","nconnect=8"]}}`
	nfsContext := map[string]string{
		common.PublishContextNFSDNSNameKey:      "nfs.example.com",
		common.PublishContextNFSVIPsKey:         "10.0.0.1,10.0.0.8",
		common.PublishContextNFSMountOptionsKey: `["vers=3","nconnect=8"]`,
	}

	tests := []struct {
		want              map[string]string
		name              string
		listDisksDisk     string
		diskType          common.DiskType
		attachedDiskIDs   []string
		wantAttachHits    int32
		wantListDisksHits int32
	}{
		{
			name:           "attach returns the NFS mount data",
			diskType:       common.DiskTypeFS,
			listDisksDisk:  listDisksDisk,
			want:           nfsContext,
			wantAttachHits: 1,
		},
		{
			name:              "already attached: no attach call, publish context from the disk",
			diskType:          common.DiskTypeFS,
			attachedDiskIDs:   []string{"vol-1"},
			listDisksDisk:     listDisksDisk,
			want:              nfsContext,
			wantListDisksHits: 1,
		},
		{
			name:              "already attached, disk read fails: empty publish context",
			diskType:          common.DiskTypeFS,
			attachedDiskIDs:   []string{"vol-1"},
			want:              nil,
			wantListDisksHits: 1,
		},
		{
			name:            "already attached block disk: no disk read, empty publish context",
			diskType:        common.DiskTypeSSD,
			attachedDiskIDs: []string{"vol-1"},
			listDisksDisk:   listDisksDisk,
			want:            nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var attachHits, listDisksHits int32
			srv := controllerAPIServer(t, tt.attachedDiskIDs, attachResult, tt.listDisksDisk, &attachHits, &listDisksHits)

			got := publishVolume(t, srv, tt.diskType).GetPublishContext()
			if (len(got) != 0 || len(tt.want) != 0) && !reflect.DeepEqual(got, tt.want) {
				t.Errorf("publish context = %v, want %v", got, tt.want)
			}
			if n := atomic.LoadInt32(&attachHits); n != tt.wantAttachHits {
				t.Errorf("attach calls = %d, want %d", n, tt.wantAttachHits)
			}
			if n := atomic.LoadInt32(&listDisksHits); n != tt.wantListDisksHits {
				t.Errorf("ListDisks calls = %d, want %d", n, tt.wantListDisksHits)
			}
		})
	}
}
