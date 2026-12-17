package fs_test

import (
	"slices"
	"sync/atomic"
	"testing"

	"github.com/crusoecloud/crusoe-csi-driver/internal/common"
)

// TestNodePublishVolume_DiskOptionsWithoutPublishContext: with no publish
// context data, the mount takes the address and the options from the same
// ListDisks call.
func TestNodePublishVolume_DiskOptionsWithoutPublishContext(t *testing.T) {
	t.Parallel()

	var listDisksHits int32
	vips := []string{"10.1.0.1", "10.1.0.8"}
	mounter := &retryMounter{fail: func(string, []string) bool { return false }}
	srv := publishAPIServerWithOptions(t, vips, []string{"vers=3", "nconnect=8"}, &listDisksHits)
	node := newPublishTestNode(srv, mounter)

	mustPublish(t, node, publishRequest(t, common.NFSMountInfo{}))

	if len(mounter.mountCalls) != 1 {
		t.Fatalf("mount calls = %d, want 1", len(mounter.mountCalls))
	}
	got := mounter.mountCalls[0]
	if got.source != "10.1.0.1:/volumes/vol-1" || !slices.Contains(got.options, "nconnect=8") {
		t.Errorf("mount = %s %v, want 10.1.0.1:/volumes/vol-1 with the disk's options", got.source, got.options)
	}
	if slices.Contains(got.options, "nconnect=16") {
		t.Errorf("mount options %v still carry the defaults", got.options)
	}
	if n := atomic.LoadInt32(&listDisksHits); n != 1 {
		t.Errorf("ListDisks calls = %d, want 1", n)
	}
}

// TestNodePublishVolume_PublishContextOptionsBeatDiskOptions: a publish context
// with only mount options still reads the disk for the address, but mounts
// with the context's options, not the disk's.
func TestNodePublishVolume_PublishContextOptionsBeatDiskOptions(t *testing.T) {
	t.Parallel()

	var listDisksHits int32
	mounter := &retryMounter{fail: func(string, []string) bool { return false }}
	srv := publishAPIServerWithOptions(t, []string{"10.1.0.1", "10.1.0.8"}, []string{"vers=3", "nconnect=4"},
		&listDisksHits)
	node := newPublishTestNode(srv, mounter)

	mustPublish(t, node, publishRequest(t, common.NFSMountInfo{MountOptions: []string{"vers=3", "nconnect=8"}}))

	ok := len(mounter.mountCalls) == 1 && slices.Contains(mounter.mountCalls[0].options, "nconnect=8") &&
		!slices.Contains(mounter.mountCalls[0].options, "nconnect=4")
	if !ok {
		t.Errorf("mounts = %v, want one mount with the publish context's options", mounter.mountCalls)
	}
}

// TestNodePublishVolume_InvalidDiskOptionsUseDefaults: invalid options on the
// disk are ignored and the defaults used, with no failed mount.
func TestNodePublishVolume_InvalidDiskOptionsUseDefaults(t *testing.T) {
	t.Parallel()

	var listDisksHits int32
	mounter := &retryMounter{fail: func(string, []string) bool { return false }}
	srv := publishAPIServerWithOptions(t, []string{"10.1.0.1", "10.1.0.8"}, []string{"vers=3", "remoteports=dns"},
		&listDisksHits)
	node := newPublishTestNode(srv, mounter)

	mustPublish(t, node, publishRequest(t, common.NFSMountInfo{}))

	if len(mounter.mountCalls) != 1 || !hasOptions(mounter.mountCalls[0].options, defaultNFSOptions()) {
		t.Errorf("mounts = %v, want one mount with the default options", mounter.mountCalls)
	}
}

// TestNodePublishVolume_BadDiskOptionsRetryWithDefaults: a mount that fails
// with the disk's own options is retried with the defaults, and later mounts of
// the volume on the node go straight to the defaults.
func TestNodePublishVolume_BadDiskOptionsRetryWithDefaults(t *testing.T) {
	t.Parallel()

	var listDisksHits int32
	mounter := &retryMounter{fail: func(_ string, options []string) bool { return slices.Contains(options, "bad=1") }}
	srv := publishAPIServerWithOptions(t, []string{"10.1.0.1", "10.1.0.8"}, []string{"vers=3", "bad=1"},
		&listDisksHits)
	node := newPublishTestNode(srv, mounter)

	mustPublish(t, node, publishRequest(t, common.NFSMountInfo{}))

	if len(mounter.mountCalls) != 2 {
		t.Fatalf("mount calls = %d, want 2 (disk options, then retry)", len(mounter.mountCalls))
	}
	retry := mounter.mountCalls[1]
	if !hasOptions(retry.options, defaultNFSOptions()) || slices.Contains(retry.options, "bad=1") {
		t.Errorf("retry mount options = %v, want the defaults", retry.options)
	}
	if n := atomic.LoadInt32(&listDisksHits); n != 2 {
		t.Errorf("ListDisks calls = %d, want 2 (first try, retry)", n)
	}

	// A second pod on the node: straight to the defaults, no failed mount.
	mounter.mountCalls = nil
	mustPublish(t, node, publishRequest(t, common.NFSMountInfo{}))
	if len(mounter.mountCalls) != 1 || !hasOptions(mounter.mountCalls[0].options, defaultNFSOptions()) {
		t.Errorf("second publish mounts = %v, want one mount with the default options", mounter.mountCalls)
	}
}
