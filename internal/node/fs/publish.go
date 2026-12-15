package fs

import (
	"errors"
	"fmt"
	"strings"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/crusoecloud/crusoe-csi-driver/internal/node"
	"k8s.io/klog/v2"
	"k8s.io/mount-utils"
)

// errTargetPathInUse means something other than the volume is mounted at the
// target path. The driver leaves it mounted.
var errTargetPathInUse = errors.New("target path already has a different mount")

func nodePublishVolume(
	mounter *mount.SafeFormatAndMount,
	resizer *mount.ResizeFs,
	mountOpts []string,
	nfsMountOptions []string,
	nfsEnabled bool,
	nfsRemotePorts string,
	nfsHost string,
	request *csi.NodePublishVolumeRequest,
) error {
	devicePath, err := getFSDevicePath(request, nfsEnabled, nfsHost)
	if err != nil {
		return fmt.Errorf("failed to get device path: %w", err)
	}

	alreadyMounted, checkErr := checkTargetPath(mounter, request, devicePath, nfsEnabled)
	if checkErr != nil {
		return checkErr
	}

	if alreadyMounted {
		return nil
	}

	switch {
	case request.GetVolumeCapability().GetBlock() != nil:
		return fmt.Errorf("%w: %s", node.ErrUnsupportedVolumeCapability, request.GetVolumeCapability())
	case request.GetVolumeCapability().GetMount() != nil:
		return (&PublishFilesystem{
			Mounter:         mounter,
			Resizer:         resizer,
			Request:         request,
			DevicePath:      devicePath,
			NFSRemotePorts:  nfsRemotePorts,
			NFSHost:         nfsHost,
			MountOpts:       mountOpts,
			NFSMountOptions: nfsMountOptions,
			NFSEnabled:      nfsEnabled,
		}).Publish()
	default:
		return fmt.Errorf("%w: %s", node.ErrUnexpectedVolumeCapability, request.GetVolumeCapability())
	}
}

// checkTargetPath reports whether the volume is already mounted at the target
// path. It never unmounts: the mount may be in use by the pod.
//   - The expected source is mounted: already mounted.
//   - The same NFS volume is mounted from another host (the disk's address
//     changed, the userspace-DNS flag flipped, or the publish context is stale
//     and an earlier retry mounted the disk's current address): already
//     mounted, keep it.
//   - Anything else is mounted: errTargetPathInUse, for someone to look at.
func checkTargetPath(
	mounter *mount.SafeFormatAndMount, request *csi.NodePublishVolumeRequest, devicePath string, nfsEnabled bool,
) (bool, error) {
	targetPath := request.GetTargetPath()

	source, mounted, err := node.MountedSource(mounter, targetPath)
	if err != nil {
		return false, fmt.Errorf("failed to verify if volume is already mounted: %w", err)
	}

	switch {
	case !mounted:
		return false, nil
	case source == devicePath:
		return true, nil
	case nfsEnabled && isNFSSourceOfVolume(source, request.GetVolumeId()):
		klog.Warningf("volume %s is already mounted at %s from %s, not the expected %s; keeping the existing mount",
			request.GetVolumeId(), targetPath, source, devicePath)

		return true, nil
	default:
		klog.Errorf("volume %s: target path %s has %s mounted, expected %s; not unmounting it",
			request.GetVolumeId(), targetPath, source, devicePath)

		return false, fmt.Errorf("%w: %s has %s mounted, expected %s", errTargetPathInUse, targetPath, source, devicePath)
	}
}

// isNFSSourceOfVolume reports whether an NFS mount source (host:/volumes/<id>,
// see getFSDevicePath) is the given volume, from any host.
func isNFSSourceOfVolume(source, volumeID string) bool {
	return volumeID != "" && strings.HasSuffix(source, ":/volumes/"+volumeID)
}
