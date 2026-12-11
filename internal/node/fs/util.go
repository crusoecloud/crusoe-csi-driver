package fs

import (
	"errors"
	"fmt"
	"strings"

	"github.com/container-storage-interface/spec/lib/go/csi"
	crusoeapi "github.com/crusoecloud/client-go/swagger/v1alpha5"
	"github.com/crusoecloud/crusoe-csi-driver/internal/common"
	"github.com/crusoecloud/crusoe-csi-driver/internal/node"
	"k8s.io/klog/v2"
)

const (
	nfsFilesystem    = "nfs"
	virtioFilesystem = "virtiofs"
)

var (
	errNoNFSMountOptions         = errors.New("mount options are empty")
	errMalformedNFSMountOption   = errors.New("mount option is empty or contains a comma or whitespace")
	errDriverOwnedNFSMountOption = errors.New("mount option is set by the driver")
)

// defaultNFSMountOptions are used when the disk has no valid mount options from
// its storage cluster.
func defaultNFSMountOptions() []string {
	return []string{
		"vers=3",
		"nconnect=16",
		"spread_reads",
		"spread_writes",
	}
}

// getNFSMountOpts returns the NFS options for mount(2): the disk's options
// (already validated), or the defaults when it has none, then remoteports.
func getNFSMountOpts(diskOptions []string, nfsRemotePorts string) []string {
	opts := defaultNFSMountOptions()
	if len(diskOptions) > 0 {
		opts = append([]string(nil), diskOptions...)
	}

	// Only add remoteports if specified
	if nfsRemotePorts != "" {
		opts = append(opts, fmt.Sprintf("remoteports=%s", nfsRemotePorts))
	}

	return opts
}

// validateNFSMountOptions checks a disk's mount options before they replace the
// defaults. Each option must be a single "key" or "key=value" with no commas or
// whitespace, so it cannot smuggle in extra options, and must not be one the
// driver sets itself (remoteports, ro, rw).
func validateNFSMountOptions(opts []string) error {
	if len(opts) == 0 {
		return errNoNFSMountOptions
	}

	for _, opt := range opts {
		if opt == "" || strings.ContainsAny(opt, ", \t\n\r") {
			return fmt.Errorf("%w: %q", errMalformedNFSMountOption, opt)
		}

		key, _, _ := strings.Cut(opt, "=")
		switch strings.ToLower(key) {
		case "remoteports", "ro", "rw":
			return fmt.Errorf("%w: %q", errDriverOwnedNFSMountOption, opt)
		}
	}

	return nil
}

func supportsFS(instance *crusoeapi.InstanceV1Alpha5) bool {
	typeSegments := strings.Split(instance.Type_, ".")
	if len(typeSegments) != node.ExpectedTypeSegments {
		klog.Infof("Unexpected instance type: %s", instance.Type_)

		return false
	}

	// All instance types support shared filesystems over NFS, regardless of SKU
	// or slice count. The per-SKU slice-count restrictions that used to live here
	// were a virtiofs-era constraint: shared disks were backed per-host, so only a
	// full node could share one. Post-NFS-migration there is no host-locality
	// requirement, and region-coordinator remains the enforcement boundary — it
	// only restricts slice counts for projects still on virtiofs (see
	// checkSharedVolumeSliceTypeandNumSlices, gated on
	// IsProjectUsingVirtiofsForSharedDisks). The CSI-side gate was therefore
	// redundant and wrongly blocked sub-full-node slices on NFS projects.
	// CRUSOE-67560.
	return true
}

func getFSDevicePath(request *csi.NodePublishVolumeRequest, supportsNfs bool, nfsIP string) (string, error) {
	switch {
	case supportsNfs:
		return fmt.Sprintf("%s:/volumes/%s", nfsIP, request.GetVolumeId()), nil
	default:
		volumeContext := request.GetVolumeContext()
		devicePath, ok := volumeContext[common.VolumeContextDiskNameKey]
		if !ok {
			return "", node.ErrVolumeMissingName
		}

		return devicePath, nil
	}
}
