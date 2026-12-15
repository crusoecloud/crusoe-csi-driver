package fs_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/mount-utils"

	"github.com/crusoecloud/crusoe-csi-driver/internal/common"
	"github.com/crusoecloud/crusoe-csi-driver/internal/node/fs"
)

// mountTableMounter keeps a mount table, so a publish to a target path finds
// what is already mounted there, and records unmounts.
type mountTableMounter struct {
	mounted  map[string]string // resolved target path -> source
	unmounts []string
	retryMounter
}

func newMountTableMounter(fail func(source string, options []string) bool) *mountTableMounter {
	return &mountTableMounter{retryMounter: retryMounter{fail: fail}, mounted: map[string]string{}}
}

// resolvePath follows symlinks the way mount-utils does when it matches a
// target path against the mount table (t.TempDir() is under a symlink on macOS).
func resolvePath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}

	return path
}

func (m *mountTableMounter) Mount(source, target, fstype string, options []string) error {
	if err := m.retryMounter.Mount(source, target, fstype, options); err != nil {
		return err
	}
	m.mounted[resolvePath(target)] = source

	return nil
}

func (m *mountTableMounter) Unmount(target string) error {
	m.unmounts = append(m.unmounts, target)
	delete(m.mounted, resolvePath(target))

	return nil
}

func (m *mountTableMounter) IsLikelyNotMountPoint(target string) (bool, error) {
	_, mounted := m.mounted[resolvePath(target)]

	return !mounted, nil
}

func (m *mountTableMounter) List() ([]mount.MountPoint, error) {
	mountPoints := make([]mount.MountPoint, 0, len(m.mounted))
	for path, source := range m.mounted {
		mountPoints = append(mountPoints, mount.MountPoint{Device: source, Path: path, Type: "nfs"})
	}

	return mountPoints, nil
}

// seedMount marks source as already mounted at target.
func (m *mountTableMounter) seedMount(t *testing.T, source, target string) {
	t.Helper()

	if err := os.MkdirAll(target, 0o750); err != nil {
		t.Fatalf("create target: %v", err)
	}
	m.mounted[resolvePath(target)] = source
}

func newMountTableTestNode(t *testing.T, diskVIPs []string, mounter *mountTableMounter) *fs.Node {
	t.Helper()

	var listDisksHits int32
	node := newPublishTestNode(publishAPIServer(t, diskVIPs, &listDisksHits), &mounter.retryMounter)
	node.Mounter = &mount.SafeFormatAndMount{Interface: mounter}

	return node
}

// TestNodePublishVolume_SameVolumeOtherHostKept: the volume is already mounted
// at the target path from another NFS host (its address changed since). The
// mount is in use by the pod, so it is kept and the publish succeeds.
func TestNodePublishVolume_SameVolumeOtherHostKept(t *testing.T) {
	t.Parallel()

	mounter := newMountTableMounter(func(string, []string) bool { return false })
	node := newMountTableTestNode(t, []string{"10.2.0.1", "10.2.0.8"}, mounter)
	request := publishRequest(t, common.NFSMountInfo{VIPs: []string{"10.1.0.1", "10.1.0.8"}})
	mounter.seedMount(t, "10.9.0.1:/volumes/vol-1", request.GetTargetPath())

	mustPublish(t, node, request)

	if len(mounter.unmounts) != 0 || len(mounter.mountCalls) != 0 {
		t.Errorf("unmounts = %v, mounts = %v; want neither", mounter.unmounts, mounter.mountCalls)
	}
}

// TestNodePublishVolume_OtherSourceAtTargetNotUnmounted: something other than
// this volume is mounted at the target path. It is left alone and the publish
// fails with AlreadyExists, naming the expected and the actual source.
func TestNodePublishVolume_OtherSourceAtTargetNotUnmounted(t *testing.T) {
	t.Parallel()

	mounter := newMountTableMounter(func(string, []string) bool { return false })
	node := newMountTableTestNode(t, []string{"10.2.0.1", "10.2.0.8"}, mounter)
	request := publishRequest(t, common.NFSMountInfo{VIPs: []string{"10.1.0.1", "10.1.0.8"}})
	mounter.seedMount(t, "10.1.0.1:/volumes/vol-2", request.GetTargetPath())

	_, err := node.NodePublishVolume(context.Background(), request)
	if status.Code(err) != codes.AlreadyExists {
		t.Fatalf("NodePublishVolume error = %v, want AlreadyExists", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "10.1.0.1:/volumes/vol-1") || !strings.Contains(msg, "10.1.0.1:/volumes/vol-2") {
		t.Errorf("error %q should name the expected and the actual source", msg)
	}
	if len(mounter.unmounts) != 0 || len(mounter.mountCalls) != 0 {
		t.Errorf("unmounts = %v, mounts = %v; want neither", mounter.unmounts, mounter.mountCalls)
	}
}

// TestNodePublishVolume_RepublishAfterFallbackKeepsMount: the retry mounted the
// volume at the disk's current address because the publish context's address
// was stale. Once the node no longer remembers that (TTL passed, or a plugin
// restart), kubelet republishes the same target path with the same stale
// context. The working mount is kept, not unmounted.
func TestNodePublishVolume_RepublishAfterFallbackKeepsMount(t *testing.T) {
	t.Parallel()

	mounter := newMountTableMounter(func(source string, _ []string) bool { return strings.HasPrefix(source, "10.1.") })
	node := newMountTableTestNode(t, []string{"10.2.0.1", "10.2.0.8"}, mounter)
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	node.SetNowForTest(func() time.Time { return now })
	request := publishRequest(t, common.NFSMountInfo{VIPs: []string{"10.1.0.1", "10.1.0.8"}})

	mustPublish(t, node, request)
	if got := mounter.mounted[resolvePath(request.GetTargetPath())]; got != "10.2.0.1:/volumes/vol-1" {
		t.Fatalf("mounted after fallback = %q, want 10.2.0.1:/volumes/vol-1", got)
	}

	now = now.Add(fs.FailedPublishContextTTL + time.Minute)
	mounter.mountCalls = nil
	mustPublish(t, node, request)

	if len(mounter.unmounts) != 0 || len(mounter.mountCalls) != 0 {
		t.Errorf("republish: unmounts = %v, mounts = %v; want neither", mounter.unmounts, mounter.mountCalls)
	}
}
