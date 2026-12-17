package fs_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	crusoeapi "github.com/crusoecloud/client-go/swagger/v1alpha5"
	"k8s.io/mount-utils"

	"github.com/crusoecloud/crusoe-csi-driver/internal/common"
	"github.com/crusoecloud/crusoe-csi-driver/internal/node/fs"
)

// retryMounter records mount calls and fails those that fail() picks. A failed
// mount removes its target directory, so the retry's already-mounted check
// stops at "path does not exist" instead of asking mount-utils whether the path
// is a mount point, which it can't answer on non-Linux test hosts.
type retryMounter struct {
	fail func(source string, options []string) bool
	mockMounter
}

func (m *retryMounter) Mount(source, target, fstype string, options []string) error {
	m.mountCalls = append(m.mountCalls, mountCall{source: source, target: target, fstype: fstype, options: options})
	if m.fail(source, options) {
		_ = os.Remove(target)

		return errMockMount
	}

	return nil
}

// publishAPIServer answers the NFS flag (on), the other flags (off) and
// ListDisks for vol-1 with diskVIPs, counting ListDisks calls.
func publishAPIServer(t *testing.T, diskVIPs []string, listDisksHits *int32) *httptest.Server {
	t.Helper()

	return publishAPIServerWithOptions(t, diskVIPs, nil, listDisksHits)
}

// publishAPIServerWithOptions is publishAPIServer with the disk's mount_spec
// options (none when diskOptions is nil).
func publishAPIServerWithOptions(
	t *testing.T, diskVIPs, diskOptions []string, listDisksHits *int32,
) *httptest.Server {
	t.Helper()

	disk := crusoeapi.DiskV1Alpha5{Id: "vol-1", Vips: diskVIPs}
	if diskOptions != nil {
		disk.MountSpec = &crusoeapi.MountSpecV1Alpha5{Options: diskOptions}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var body interface{}
		switch {
		case strings.HasSuffix(r.URL.Path, "/storage/disks"):
			atomic.AddInt32(listDisksHits, 1)
			body = map[string][]crusoeapi.DiskV1Alpha5{"items": {disk}}
		case strings.HasSuffix(r.URL.Path, "is-using-nfs"):
			body = map[string]bool{"enabled": true}
		default:
			body = map[string]bool{"enabled": false}
		}
		if err := json.NewEncoder(w).Encode(body); err != nil {
			t.Errorf("encode response: %v", err)
		}
	}))
	t.Cleanup(srv.Close)

	return srv
}

func newPublishTestNode(srv *httptest.Server, mounter *retryMounter) *fs.Node {
	cfg := crusoeapi.NewConfiguration()
	cfg.BasePath = srv.URL
	cfg.HTTPClient = srv.Client()

	n := newTestNode(srv, "some-other-location")
	n.CrusoeClient = crusoeapi.NewAPIClient(cfg)
	n.Mounter = &mount.SafeFormatAndMount{Interface: mounter}

	return n
}

func publishRequest(t *testing.T, info common.NFSMountInfo) *csi.NodePublishVolumeRequest {
	t.Helper()

	publishContext, err := info.ToPublishContext()
	if err != nil {
		t.Fatalf("ToPublishContext: %v", err)
	}

	return &csi.NodePublishVolumeRequest{
		VolumeId:       "vol-1",
		TargetPath:     filepath.Join(t.TempDir(), "mount"),
		PublishContext: publishContext,
		VolumeCapability: &csi.VolumeCapability{
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
		},
	}
}

func defaultNFSOptions() []string {
	return []string{"vers=3", "nconnect=16", "spread_reads", "spread_writes"}
}

func mustPublish(t *testing.T, node *fs.Node, request *csi.NodePublishVolumeRequest) {
	t.Helper()

	if _, err := node.NodePublishVolume(context.Background(), request); err != nil {
		t.Fatalf("NodePublishVolume: %v", err)
	}
}

func hasOptions(got, want []string) bool {
	for _, o := range want {
		if !slices.Contains(got, o) {
			return false
		}
	}

	return true
}

// TestNodePublishVolume_BadOptionsRetryWithDefaults: a mount that fails with
// the publish context's options is retried with the default options.
func TestNodePublishVolume_BadOptionsRetryWithDefaults(t *testing.T) {
	t.Parallel()

	var listDisksHits int32
	vips := []string{"10.1.0.1", "10.1.0.8"}
	mounter := &retryMounter{fail: func(_ string, options []string) bool { return slices.Contains(options, "bad=1") }}
	node := newPublishTestNode(publishAPIServer(t, vips, &listDisksHits), mounter)

	mustPublish(t, node, publishRequest(t, common.NFSMountInfo{VIPs: vips, MountOptions: []string{"vers=3", "bad=1"}}))

	if len(mounter.mountCalls) != 2 {
		t.Fatalf("mount calls = %d, want 2 (publish context, then retry)", len(mounter.mountCalls))
	}
	retry := mounter.mountCalls[1]
	if retry.source != "10.1.0.1:/volumes/vol-1" || !hasOptions(retry.options, defaultNFSOptions()) {
		t.Errorf("retry mount = %s %v, want 10.1.0.1:/volumes/vol-1 with default options", retry.source, retry.options)
	}
	if slices.Contains(retry.options, "bad=1") {
		t.Errorf("retry mount options %v still carry the publish context options", retry.options)
	}
	if n := atomic.LoadInt32(&listDisksHits); n != 1 {
		t.Errorf("ListDisks calls = %d, want 1 (retry only)", n)
	}
}

// TestNodePublishVolume_FailedPublishContextRemembered: once a publish context
// failed and the retry worked, later mounts of the volume on the node skip it.
// A new publish context (a new attachment) is tried again.
func TestNodePublishVolume_FailedPublishContextRemembered(t *testing.T) {
	t.Parallel()

	var listDisksHits int32
	vips := []string{"10.1.0.1", "10.1.0.8"}
	mounter := &retryMounter{fail: func(_ string, options []string) bool { return slices.Contains(options, "bad=1") }}
	node := newPublishTestNode(publishAPIServer(t, vips, &listDisksHits), mounter)
	bad := common.NFSMountInfo{VIPs: vips, MountOptions: []string{"vers=3", "bad=1"}}

	mustPublish(t, node, publishRequest(t, bad))

	// A second pod on the node: the failed publish context is skipped.
	mounter.mountCalls = nil
	mustPublish(t, node, publishRequest(t, bad))
	if len(mounter.mountCalls) != 1 || !hasOptions(mounter.mountCalls[0].options, defaultNFSOptions()) {
		t.Errorf("second publish mounts = %v, want one mount with default options", mounter.mountCalls)
	}

	// A new attachment with different options: tried again.
	mounter.mountCalls = nil
	fixed := common.NFSMountInfo{VIPs: vips, MountOptions: []string{"vers=3", "nconnect=8"}}
	mustPublish(t, node, publishRequest(t, fixed))
	if len(mounter.mountCalls) != 1 || !slices.Contains(mounter.mountCalls[0].options, "nconnect=8") {
		t.Errorf("third publish mounts = %v, want one mount with the new options", mounter.mountCalls)
	}
}

// TestNodePublishVolume_StaleAddressRetryWithDiskVIPs: a mount that fails at
// the publish context's address is retried at the disk's current VIPs.
func TestNodePublishVolume_StaleAddressRetryWithDiskVIPs(t *testing.T) {
	t.Parallel()

	var listDisksHits int32
	mounter := &retryMounter{fail: func(source string, _ []string) bool { return strings.HasPrefix(source, "10.1.") }}
	node := newPublishTestNode(publishAPIServer(t, []string{"10.2.0.1", "10.2.0.8"}, &listDisksHits), mounter)
	info := common.NFSMountInfo{VIPs: []string{"10.1.0.1", "10.1.0.8"}}

	mustPublish(t, node, publishRequest(t, info))

	if len(mounter.mountCalls) != 2 {
		t.Fatalf("mount calls = %d, want 2 (publish context, then retry)", len(mounter.mountCalls))
	}
	retry := mounter.mountCalls[1]
	if retry.source != "10.2.0.1:/volumes/vol-1" || !slices.Contains(retry.options, "remoteports=10.2.0.1-10.2.0.8") {
		t.Errorf("retry mount = %s %v, want the disk's VIPs 10.2.0.1-10.2.0.8", retry.source, retry.options)
	}
}

// TestNodePublishVolume_RetryFailsKeepsPublishContext: when the retry fails
// too, the error is returned and the publish context is not marked as failed,
// so the next call tries it again.
func TestNodePublishVolume_RetryFailsKeepsPublishContext(t *testing.T) {
	t.Parallel()

	var listDisksHits int32
	vips := []string{"10.1.0.1", "10.1.0.8"}
	mounter := &retryMounter{fail: func(string, []string) bool { return true }}
	node := newPublishTestNode(publishAPIServer(t, vips, &listDisksHits), mounter)
	info := common.NFSMountInfo{VIPs: vips, MountOptions: []string{"vers=3", "nconnect=8"}}

	if _, err := node.NodePublishVolume(context.Background(), publishRequest(t, info)); err == nil {
		t.Fatal("NodePublishVolume succeeded, want an error")
	}
	if len(mounter.mountCalls) != 2 {
		t.Fatalf("mount calls = %d, want 2", len(mounter.mountCalls))
	}

	mounter.mountCalls = nil
	if _, err := node.NodePublishVolume(context.Background(), publishRequest(t, info)); err == nil {
		t.Fatal("second NodePublishVolume succeeded, want an error")
	}
	if len(mounter.mountCalls) == 0 || !slices.Contains(mounter.mountCalls[0].options, "nconnect=8") {
		t.Errorf("next publish first mount = %v, want the publish context options again", mounter.mountCalls)
	}
}

// TestNodePublishVolume_NoPublishContextNoRetry: without publish context data
// a failed mount is not retried (it already used the disk and the defaults).
func TestNodePublishVolume_NoPublishContextNoRetry(t *testing.T) {
	t.Parallel()

	var listDisksHits int32
	mounter := &retryMounter{fail: func(string, []string) bool { return true }}
	node := newPublishTestNode(publishAPIServer(t, []string{"10.1.0.1"}, &listDisksHits), mounter)

	if _, err := node.NodePublishVolume(context.Background(), publishRequest(t, common.NFSMountInfo{})); err == nil {
		t.Fatal("NodePublishVolume succeeded, want an error")
	}
	if len(mounter.mountCalls) != 1 {
		t.Errorf("mount calls = %d, want 1", len(mounter.mountCalls))
	}
}

// TestNodePublishVolume_IdenticalRetrySkipped: when the disk's address and the
// defaults match what the publish context gave, a retry would repeat the same
// mount (e.g. during a storage outage), so the first error is returned.
func TestNodePublishVolume_IdenticalRetrySkipped(t *testing.T) {
	t.Parallel()

	vips := []string{"10.1.0.1", "10.1.0.8"}
	tests := []struct {
		name string
		info common.NFSMountInfo
	}{
		{name: "no options in the context", info: common.NFSMountInfo{VIPs: vips}},
		{name: "default options in the context", info: common.NFSMountInfo{VIPs: vips, MountOptions: defaultNFSOptions()}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var listDisksHits int32
			mounter := &retryMounter{fail: func(string, []string) bool { return true }}
			node := newPublishTestNode(publishAPIServer(t, vips, &listDisksHits), mounter)

			if _, err := node.NodePublishVolume(context.Background(), publishRequest(t, tt.info)); err == nil {
				t.Fatal("NodePublishVolume succeeded, want an error")
			}
			if len(mounter.mountCalls) != 1 {
				t.Errorf("mount calls = %d, want 1 (retry skipped)", len(mounter.mountCalls))
			}
			if n := atomic.LoadInt32(&listDisksHits); n != 1 {
				t.Errorf("ListDisks calls = %d, want 1 (to plan the retry)", n)
			}
		})
	}
}

// TestNodePublishVolume_FailedPublishContextExpires: a remembered publish
// context is tried again once failedPublishContextTTL has passed.
func TestNodePublishVolume_FailedPublishContextExpires(t *testing.T) {
	t.Parallel()

	var listDisksHits int32
	vips := []string{"10.1.0.1", "10.1.0.8"}
	mounter := &retryMounter{fail: func(_ string, options []string) bool { return slices.Contains(options, "bad=1") }}
	node := newPublishTestNode(publishAPIServer(t, vips, &listDisksHits), mounter)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	node.SetNowForTest(func() time.Time { return now })
	bad := common.NFSMountInfo{VIPs: vips, MountOptions: []string{"vers=3", "bad=1"}}

	mustPublish(t, node, publishRequest(t, bad))

	now = now.Add(fs.FailedPublishContextTTL - time.Minute)
	mounter.mountCalls = nil
	mustPublish(t, node, publishRequest(t, bad))
	if len(mounter.mountCalls) != 1 || slices.Contains(mounter.mountCalls[0].options, "bad=1") {
		t.Errorf("mounts within the TTL = %v, want one mount without the publish context options", mounter.mountCalls)
	}

	now = now.Add(2 * time.Minute)
	mounter.mountCalls = nil
	mustPublish(t, node, publishRequest(t, bad))
	if len(mounter.mountCalls) != 2 || !slices.Contains(mounter.mountCalls[0].options, "bad=1") {
		t.Errorf("mounts after the TTL = %v, want the publish context tried first, then the retry", mounter.mountCalls)
	}
}

// TestNodePublishVolume_NonMountErrorNotRetried: errors that are not a failed
// mount (here an unsupported volume capability) are returned without a retry.
func TestNodePublishVolume_NonMountErrorNotRetried(t *testing.T) {
	t.Parallel()

	var listDisksHits int32
	mounter := &retryMounter{fail: func(string, []string) bool { return false }}
	node := newPublishTestNode(publishAPIServer(t, []string{"10.2.0.1"}, &listDisksHits), mounter)
	request := publishRequest(t, common.NFSMountInfo{VIPs: []string{"10.1.0.1"}})
	request.VolumeCapability = &csi.VolumeCapability{AccessType: &csi.VolumeCapability_Block{}}

	if _, err := node.NodePublishVolume(context.Background(), request); err == nil {
		t.Fatal("NodePublishVolume succeeded, want an error")
	}
	if len(mounter.mountCalls) != 0 {
		t.Errorf("mount calls = %d, want 0", len(mounter.mountCalls))
	}
	if n := atomic.LoadInt32(&listDisksHits); n != 0 {
		t.Errorf("ListDisks calls = %d, want 0 (no retry)", n)
	}
}
