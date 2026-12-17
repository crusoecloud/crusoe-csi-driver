package fs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	crusoeapi "github.com/crusoecloud/client-go/swagger/v1alpha5"
	"github.com/crusoecloud/crusoe-csi-driver/internal/common"
	"github.com/crusoecloud/crusoe-csi-driver/internal/crusoe"
	"github.com/crusoecloud/crusoe-csi-driver/internal/node"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog/v2"
	"k8s.io/mount-utils"
)

const (
	crusoeCloudDNSNFSHost = "nfs.crusoecloudcompute.com"

	// dnsFallbackLocation is the single region where the legacy secondary-cluster
	// fallback routes mounts through DNS (remoteports=dns) instead of configured
	// IPs (see useDNSForMount). It is a deliberate, region-scoped carveout; the
	// value is a public region slug. If the carveout needs to outlive this
	// region, drive it off a CLI flag rather than hardcoding.
	dnsFallbackLocation = "eu-iceland1-a"

	// dnsRemotePorts aliases crusoe.DNSRemotePortsValue (the single source of
	// truth for the vastnfs "remoteports=dns" sentinel) so the two packages
	// cannot silently diverge. The value "dns" tells the NFS kernel module to
	// resolve the server name itself via the dns_resolver keyring upcall, rather
	// than being handed an explicit IP list.
	dnsRemotePorts = crusoe.DNSRemotePortsValue

	// publishRetryTimeout bounds the API calls of a retried mount. The retry
	// does not use the caller's context: the failed first mount may already have
	// used up kubelet's deadline (a mount to an unreachable address takes about
	// two minutes to fail).
	publishRetryTimeout = 30 * time.Second

	// failedPublishContextTTL is how long a publish context that failed to
	// mount is skipped on this node. It bounds the damage when a good context is
	// remembered by mistake, e.g. when an outage ended between the first mount
	// and the retry.
	failedPublishContextTTL = time.Hour

	// publishContextFallbackLog prefixes the fallback's log lines, so they are
	// easy to find.
	publishContextFallbackLog = "NFS publish context fallback"
)

type Node struct {
	csi.UnimplementedNodeServer
	CrusoeClient     *crusoeapi.APIClient
	CrusoeHTTPClient *http.Client
	HostInstance     *crusoeapi.InstanceV1Alpha5
	Mounter          *mount.SafeFormatAndMount
	Resizer          *mount.ResizeFs

	// VolumeLocks serialises node operations per target path. Zero value is
	// usable, so it needs no explicit initialisation. See node.VolumeLocks.
	// Placed with the pointer-bearing fields: govet fieldalignment wants them
	// contiguous, and sync.Map inside it carries pointers.
	VolumeLocks node.VolumeLocks

	// failedPublishContexts maps the publish contexts (see publishContextKey)
	// whose NFS data failed to mount on this node, while a retry without them
	// worked, to when that happened. For failedPublishContextTTL after that,
	// mounts of the volume skip the publish context and read the disk. In memory
	// only: a restart forgets it and pays one more failed mount.
	failedPublishContexts sync.Map

	// now returns the current time; nil means time.Now. Tests replace it.
	now func() time.Time

	CrusoeAPIEndpoint string
	NFSHost           string
	DiskType          common.DiskType
	PluginName        string
	PluginVersion     string
	NFSRemotePorts    string
	// NFSOverrideHost and NFSOverridePorts hold the nfs-target-override (see
	// ParseNFSTargetOverride). When set, they replace the NFS target for every
	// volume this node mounts.
	NFSOverrideHost   string
	NFSOverridePorts  string
	Capabilities      []*csi.NodeServiceCapability
	MaxVolumesPerNode int64
}

func (d *Node) NodeStageVolume(_ context.Context, _ *csi.NodeStageVolumeRequest) (
	*csi.NodeStageVolumeResponse,
	error,
) {
	klog.Errorf("%s: NodeStageVolume", common.ErrNotImplemented)

	return nil, status.Errorf(codes.Unimplemented, "%s: NodeStageVolume", common.ErrNotImplemented)
}

func (d *Node) NodeUnstageVolume(_ context.Context, _ *csi.NodeUnstageVolumeRequest) (
	*csi.NodeUnstageVolumeResponse,
	error,
) {
	klog.Errorf("%s: NodeUnstageVolume", common.ErrNotImplemented)

	return nil, status.Errorf(codes.Unimplemented, "%s: NodeUnstageVolume", common.ErrNotImplemented)
}

func (d *Node) NodePublishVolume(ctx context.Context, request *csi.NodePublishVolumeRequest) (
	*csi.NodePublishVolumeResponse,
	error,
) {
	klog.Infof("Received request to publish volume: %+v", request)

	// Serialise on the target path, not the volume ID. A shared-FS volume is
	// published to a separate target path per pod and the CSI spec allows those
	// calls to run concurrently, so locking per volume would refuse legitimate
	// work. Locking per target closes the actual race: kubelet re-drives
	// NodePublishVolume for the same target when its deadline expires, and two
	// concurrent calls both passed the already-mounted check and both mounted,
	// leaving the second to fail EBUSY from mount(2).
	//
	// csi-driver-nfs keys the same lock on volumeID + "-" + targetPath. The
	// target path already carries the PV name, which is one to one with a volume,
	// so both keys partition the same way and the prefix adds nothing here.
	targetPath := request.GetTargetPath()
	if !d.VolumeLocks.TryAcquire(targetPath) {
		klog.Warningf("operation already in progress for target path %s, returning Aborted", targetPath)

		return nil, status.Errorf(codes.Aborted, node.VolumeOperationAlreadyExistsFmt, targetPath)
	}
	defer d.VolumeLocks.Release(targetPath)

	nfsEnabled, err := crusoe.GetNFSFlag(ctx, d.CrusoeHTTPClient, d.CrusoeAPIEndpoint, d.HostInstance.ProjectId)
	if err != nil {
		klog.Errorf("%s: %s", node.ErrFailedToFetchNFSFlag, err)

		return nil, status.Errorf(codes.Internal, "%s: %s", node.ErrFailedToFetchNFSFlag, err)
	}
	klog.Infof("NFS enabled: %v", nfsEnabled)

	var mountOpts []string

	if request.GetReadonly() {
		// Read-only volumes cannot be written to in any way
		mountOpts = append(mountOpts, node.ReadOnlyMountOption)
	}

	var mountInfo *common.NFSMountInfo
	remembered := false
	if nfsEnabled {
		mountInfo, remembered = d.getPublishContextMountInfo(request)
	}

	// A mount whose NFS data failed on this node recently uses the defaults, as
	// the retry that worked did, rather than the disk's own options.
	first := d.planNFSMount(ctx, request.GetVolumeId(), nfsEnabled, mountInfo, !remembered)
	err = first.publish(d, request, mountOpts, nfsEnabled)
	// Retry when the first try used NFS data that the defaults can replace: an
	// address or options from the publish context, or options from the API.
	if (mountInfo != nil || first.options != nil) && errors.Is(err, node.ErrFailedMount) {
		err = d.retryPublishWithoutPublishContext(ctx, request, mountOpts, first, err)
	}
	if err != nil {
		klog.Errorf("failed to publish volume %s: %s", request.GetVolumeId(), err.Error())

		code := codes.Internal
		if errors.Is(err, errTargetPathInUse) {
			code = codes.AlreadyExists
		}

		return nil, status.Errorf(code, "failed to publish volume %s: %s", request.GetVolumeId(), err.Error())
	}

	klog.Infof("Successfully published volume: %s", request.GetVolumeId())

	return &csi.NodePublishVolumeResponse{}, nil
}

// resolveNFSTarget determines the NFS host and remoteports value to use when
// publishing a volume.
//
// The entire userspace-resolution path is gated behind a single feature flag.
// When the flag is OFF — or unavailable — behaviour is identical to the released
// driver: legacyResolveNFSTarget emits the target (possibly the literal "dns")
// and the kernel resolves it via the dns_resolver keyring upcall.
//
// When the flag is ON, we prefer the per-disk target (Vips absolutely, else
// DnsName) and resolve it in-process so the kernel never receives "dns" — this
// avoids the keyring upcall and the resolver failure modes it can hit (an ENOKEY
// race between concurrent mounts, and EPROTONOSUPPORT / refused-AAAA failures
// from an unspecified-IPv6 answer). Any failure or timeout in the new path falls
// back wholesale to legacyResolveNFSTarget, so a resolver problem is never worse
// than today's behaviour.
//
// The nfs-target-override setting beats all of the above and
// skips the disk lookup and both flag fetches.
func (d *Node) resolveNFSTarget(
	ctx context.Context, volumeID string, nfsEnabled bool, mountInfo *common.NFSMountInfo,
) (nfsHost, nfsRemotePorts string, disk *crusoeapi.DiskV1Alpha5) {
	if d.NFSOverrideHost != "" {
		klog.Infof("Using NFS target override for volume %s: host=%s remoteports=%s",
			volumeID, d.NFSOverrideHost, d.NFSOverridePorts)

		return d.NFSOverrideHost, d.NFSOverridePorts, nil
	}

	disk = d.getDiskForNFSTarget(ctx, volumeID, nfsEnabled, mountInfo)
	nfsHost, nfsRemotePorts = d.resolveNFSTargetForDisk(ctx, volumeID, disk)

	return nfsHost, nfsRemotePorts, disk
}

// resolveNFSTargetForDisk is resolveNFSTarget after the disk has been read.
func (d *Node) resolveNFSTargetForDisk(
	ctx context.Context, volumeID string, disk *crusoeapi.DiskV1Alpha5,
) (nfsHost, nfsRemotePorts string) {
	if !d.userspaceDNSResolutionEnabled(ctx) {
		return d.legacyResolveNFSTarget(ctx, disk)
	}

	// FF on: prefer the per-disk target (Vips-first). If there is no usable
	// per-disk target, the legacy result is both the raw source and the
	// fallback, so resolve it once and reuse it.
	rawHost, rawRemotePorts, fromVips := "", "", false
	if disk != nil {
		rawHost, rawRemotePorts, fromVips = crusoe.ResolveNFSTarget(disk)
	}
	if !fromVips {
		rawHost, rawRemotePorts = d.legacyResolveNFSTarget(ctx, disk)
	}

	// Either target may be a "dns" value; materialize it so the kernel never
	// performs the dns_resolver upcall.
	newHost, newRemotePorts, err := materializeNFSTarget(ctx, rawHost, rawRemotePorts)
	if err != nil {
		klog.Warningf("userspace NFS resolution failed for volume %s (host=%s remoteports=%s), "+
			"falling back to legacy behaviour: %s", volumeID, rawHost, rawRemotePorts, err.Error())

		if fromVips {
			// Raw target came from Vips; fall back to the legacy result.
			return d.legacyResolveNFSTarget(ctx, disk)
		}

		// Raw target already is the legacy result; reuse it without re-fetching
		// the feature flag.
		return rawHost, rawRemotePorts
	}

	klog.Infof("Resolved NFS target (userspace) for %s: host=%s remoteports=%s (raw host=%s remoteports=%s)",
		volumeID, newHost, newRemotePorts, rawHost, rawRemotePorts)

	return newHost, newRemotePorts
}

// nfsMount is what an NFS mount of a volume uses: the server, the remoteports
// value and the disk's mount options (nil means the defaults).
type nfsMount struct {
	host        string
	remotePorts string
	options     []string
}

// planNFSMount resolves the NFS target and mount options for a volume. A nil
// mountInfo means the disk is read from the API. The options come from the
// publish context when it has any; otherwise, when diskOptions is set, from the
// disk read from the API (its mount_spec), in the same ListDisks call as the
// address. Options that are missing or invalid mean the defaults. The retry
// passes diskOptions false, so it always uses the defaults.
func (d *Node) planNFSMount(
	ctx context.Context, volumeID string, nfsEnabled bool, mountInfo *common.NFSMountInfo, diskOptions bool,
) nfsMount {
	host, remotePorts, disk := d.resolveNFSTarget(ctx, volumeID, nfsEnabled, mountInfo)

	options := getValidMountOptions(volumeID, mountInfo)
	if diskOptions && (mountInfo == nil || mountInfo.MountOptions == nil) {
		options = getValidDiskMountOptions(volumeID, disk)
	}

	return nfsMount{host: host, remotePorts: remotePorts, options: options}
}

func (m nfsMount) publish(d *Node, request *csi.NodePublishVolumeRequest, mountOpts []string, nfsEnabled bool) error {
	return nodePublishVolume(d.Mounter, d.Resizer, mountOpts, m.options, nfsEnabled, m.remotePorts, m.host, request)
}

// sameAs reports whether two mounts would be identical, counting no options as
// the defaults.
func (m nfsMount) sameAs(other nfsMount) bool {
	effective := func(options []string) []string {
		if len(options) == 0 {
			return defaultNFSMountOptions()
		}

		return options
	}

	return m.host == other.host && m.remotePorts == other.remotePorts &&
		slices.Equal(effective(m.options), effective(other.options))
}

// retryPublishWithoutPublishContext retries a mount that failed with NFS data
// from the publish context or with the disk's own mount options, the way the
// driver mounted before that data existed: the disk's current dns_name/vips
// from the API and the default mount options. That recovers from a bad option
// set and from an address that changed after attach, neither of which can be
// fixed in the publish context, since it is written once at attach. If the
// retry would be the same mount as the first try (the data already matched the
// disk and the defaults, as during a storage outage), it is skipped. If the
// retry works, mounts of the volume on this node use the disk's address and the
// defaults for failedPublishContextTTL.
func (d *Node) retryPublishWithoutPublishContext(ctx context.Context, request *csi.NodePublishVolumeRequest,
	mountOpts []string, first nfsMount, firstErr error,
) error {
	volumeID := request.GetVolumeId()

	retryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), publishRetryTimeout)
	defer cancel()

	retry := d.planNFSMount(retryCtx, volumeID, true, nil, false)
	if retry.sameAs(first) {
		klog.Warningf("%s: mounting volume %s failed; not retrying, since the disk's address and the default "+
			"options match the first try: %s", publishContextFallbackLog, volumeID, firstErr)

		return firstErr
	}

	klog.Warningf("%s: mounting volume %s failed (host=%s remoteports=%s options=%v), retrying with the "+
		"disk read from the API and default options (host=%s remoteports=%s): %s",
		publishContextFallbackLog, volumeID, first.host, first.remotePorts, first.options,
		retry.host, retry.remotePorts, firstErr)

	if err := retry.publish(d, request, mountOpts, true); err != nil {
		return fmt.Errorf("%w (retry without publish context NFS data: %w)", firstErr, err)
	}

	d.failedPublishContexts.Store(publishContextKey(request), d.clock()())
	klog.Warningf("%s: mounted volume %s with the disk's address and the default options; mounts of it on "+
		"this node will do the same for the next %s", publishContextFallbackLog, volumeID, failedPublishContextTTL)

	return nil
}

// getPublishContextMountInfo returns the NFS mount data from the publish
// context, or nil when there is none. remembered is true when this volume's
// NFS data (the publish context's, or the disk's own options when the context
// has none) failed to mount on this node within failedPublishContextTTL; the
// data is then skipped (nil) and the mount uses the disk's address and the
// defaults. Unlike parsePublishContextMountInfo, it skips data remembered as
// failed.
func (d *Node) getPublishContextMountInfo(
	request *csi.NodePublishVolumeRequest,
) (info *common.NFSMountInfo, remembered bool) {
	key := publishContextKey(request)
	if stored, failed := d.failedPublishContexts.Load(key); failed {
		failedAt, ok := stored.(time.Time)
		if ok && d.clock()().Sub(failedAt) < failedPublishContextTTL {
			klog.Infof("%s: the NFS mount data of volume %s failed to mount on this node at %s, using the "+
				"disk's address and the default options", publishContextFallbackLog, request.GetVolumeId(),
				failedAt.Format(time.RFC3339))

			return nil, true
		}

		d.failedPublishContexts.Delete(key)
		klog.Infof("%s: trying the NFS mount data of volume %s again, %s after it failed",
			publishContextFallbackLog, request.GetVolumeId(), failedPublishContextTTL)
	}

	return parsePublishContextMountInfo(request), false
}

func (d *Node) clock() func() time.Time {
	if d.now != nil {
		return d.now
	}

	return time.Now
}

// publishContextKey identifies a volume's NFS publish context data. A new
// attachment that carries different data gets a different key, so it is tried.
func publishContextKey(request *csi.NodePublishVolumeRequest) string {
	publishContext := request.GetPublishContext()

	return strings.Join([]string{
		request.GetVolumeId(),
		publishContext[common.PublishContextNFSDNSNameKey],
		publishContext[common.PublishContextNFSVIPsKey],
		publishContext[common.PublishContextNFSMountOptionsKey],
	}, "\x00")
}

// parsePublishContextMountInfo returns the NFS mount data the controller put in
// the publish context, or nil when there is none (an older controller, a disk
// that was already attached, or a disk the API returned no mount data for), in
// which case the node reads the disk itself.
func parsePublishContextMountInfo(request *csi.NodePublishVolumeRequest) *common.NFSMountInfo {
	info, found, err := common.NFSMountInfoFromPublishContext(request.GetPublishContext())
	if !found {
		klog.Infof("no NFS mount info in publish context for volume %s, reading the disk", request.GetVolumeId())

		return nil
	}

	if err != nil {
		klog.Warningf("volume %s: %s; using default mount options", request.GetVolumeId(), err)
	}

	klog.Infof("NFS mount info from publish context for volume %s: dns_name=%q vips=%v mount_options=%v",
		request.GetVolumeId(), info.DNSName, info.VIPs, info.MountOptions)

	return &info
}

// getValidMountOptions returns the publish context's mount options when they
// are valid, or nil so the driver uses its defaults.
func getValidMountOptions(volumeID string, mountInfo *common.NFSMountInfo) []string {
	if mountInfo == nil || mountInfo.MountOptions == nil {
		return nil
	}

	return validOrNil(volumeID, "publish context", mountInfo.MountOptions)
}

// getValidDiskMountOptions returns the mount options of a disk read from the
// API (its mount_spec) when they are valid, or nil so the driver uses its
// defaults. A disk built from the publish context has no mount_spec.
func getValidDiskMountOptions(volumeID string, disk *crusoeapi.DiskV1Alpha5) []string {
	if disk == nil || disk.MountSpec == nil || disk.MountSpec.Options == nil {
		return nil
	}

	return validOrNil(volumeID, "disk", disk.MountSpec.Options)
}

func validOrNil(volumeID, source string, options []string) []string {
	if err := validateNFSMountOptions(options); err != nil {
		klog.Warningf("ignoring %s mount options %v for volume %s, using defaults: %s",
			source, options, volumeID, err)

		return nil
	}

	return options
}

// getDiskForNFSTarget returns the disk data NFS target resolution reads: from the
// publish context when the controller sent a target (DNS name or VIPs),
// otherwise from the API. A publish context with only mount options still
// needs the disk read for its target.
func (d *Node) getDiskForNFSTarget(
	ctx context.Context, volumeID string, nfsEnabled bool, mountInfo *common.NFSMountInfo,
) *crusoeapi.DiskV1Alpha5 {
	if nfsEnabled && mountInfo != nil && (mountInfo.DNSName != "" || len(mountInfo.VIPs) > 0) {
		return &crusoeapi.DiskV1Alpha5{Id: volumeID, DnsName: mountInfo.DNSName, Vips: mountInfo.VIPs}
	}

	return d.fetchDiskOrNil(ctx, volumeID, nfsEnabled)
}

// fetchDiskOrNil returns the disk for volumeID, or nil if NFS is disabled, the
// volumeID is empty, or the lookup fails. A nil disk drives resolution to the
// configured defaults.
func (d *Node) fetchDiskOrNil(
	ctx context.Context, volumeID string, nfsEnabled bool,
) *crusoeapi.DiskV1Alpha5 {
	if !nfsEnabled || volumeID == "" {
		return nil
	}
	disk, err := crusoe.FindDiskByIDFallible(ctx, d.CrusoeClient, d.HostInstance.ProjectId, volumeID)
	if err != nil {
		klog.Warningf("failed to fetch disk %s for NFS target resolution: %s", volumeID, err.Error())

		return nil
	}

	return disk
}

// userspaceDNSResolutionEnabled reports whether the project has opted into
// CSI-side NFS DNS resolution. It defaults to false (legacy behaviour) on any
// flag-fetch error, so an unreachable or not-yet-deployed flag endpoint keeps
// today's behaviour.
func (d *Node) userspaceDNSResolutionEnabled(ctx context.Context) bool {
	enabled, err := crusoe.GetUserspaceDNSResolutionFlag(
		ctx, d.CrusoeHTTPClient, d.CrusoeAPIEndpoint, d.HostInstance.ProjectId)
	if err != nil {
		klog.Warningf("failed to fetch userspace-DNS-resolution flag, defaulting to legacy resolution: %s",
			err.Error())

		return false
	}

	return enabled
}

// legacyResolveNFSTarget reproduces the previously-released resolution exactly:
// DnsName-first per-disk resolution, then the configured CLI-flag defaults or
// the secondary-cluster DNS fallback. It performs NO userspace materialization
// — a "dns" remoteports value is handed to the kernel as-is. This is the
// behaviour the FF-off path and every failure/timeout fall back to.
func (d *Node) legacyResolveNFSTarget(
	ctx context.Context, disk *crusoeapi.DiskV1Alpha5,
) (nfsHost, nfsRemotePorts string) {
	if disk != nil {
		if host, remotePorts, ok := crusoe.ResolveNFSTargetLegacy(disk); ok {
			klog.Infof("Resolved NFS target (legacy) from disk API: host=%s remoteports=%s", host, remotePorts)

			return host, remotePorts
		}
	}

	nfsHost = d.NFSHost
	nfsRemotePorts = d.NFSRemotePorts
	klog.Infof("Host instance location: %q, DNS-fallback location: %q", d.HostInstance.Location, dnsFallbackLocation)
	if d.useDNSForMount(ctx) {
		klog.Warningf("falling back to DNS-based NFS host: %s", crusoeCloudDNSNFSHost)
		nfsHost = crusoeCloudDNSNFSHost
		nfsRemotePorts = dnsRemotePorts
	} else {
		klog.Warningf("falling back to configured IP-based NFS host: %s with remote ports: %s",
			nfsHost, nfsRemotePorts)
	}

	return nfsHost, nfsRemotePorts
}

func (d *Node) useDNSForMount(ctx context.Context) bool {
	useSecondaryVast, err := crusoe.GetVastUseSecondaryClusterFlag(
		ctx, d.CrusoeHTTPClient, d.CrusoeAPIEndpoint, d.HostInstance.ProjectId)
	if err != nil {
		klog.Errorf("failed to fetch VastUseSecondaryCluster flag: %s", err.Error())

		return false
	}

	return useSecondaryVast && d.HostInstance.Location == dnsFallbackLocation
}

func (d *Node) NodeUnpublishVolume(_ context.Context, request *csi.NodeUnpublishVolumeRequest) (
	*csi.NodeUnpublishVolumeResponse,
	error,
) {
	klog.Infof("Received request to unpublish volume: %+v", request)

	// Same key as NodePublishVolume, so publish and unpublish for one target
	// cannot interleave. Without this an unpublish can tear down a mount a
	// concurrent publish just completed.
	targetPath := request.GetTargetPath()
	if !d.VolumeLocks.TryAcquire(targetPath) {
		klog.Warningf("operation already in progress for target path %s, returning Aborted", targetPath)

		return nil, status.Errorf(codes.Aborted, node.VolumeOperationAlreadyExistsFmt, targetPath)
	}
	defer d.VolumeLocks.Release(targetPath)

	err := mount.CleanupMountPoint(targetPath, d.Mounter, false)
	if err != nil {
		klog.Errorf("failed to cleanup mount point for volume %s: %s", request.GetVolumeId(), err.Error())

		return nil, status.Errorf(codes.Internal, "failed to cleanup mount point for volume %s: %s",
			request.GetVolumeId(), err.Error())
	}

	klog.Infof("Successfully unpublished volume: %s", request.GetVolumeId())

	return &csi.NodeUnpublishVolumeResponse{}, nil
}

func (d *Node) NodeGetVolumeStats(_ context.Context, req *csi.NodeGetVolumeStatsRequest) (
	*csi.NodeGetVolumeStatsResponse,
	error,
) {
	//nolint:wrapcheck // error is already a gRPC status; wrapping would lose the status code
	return node.GetVolumeStats(req)
}

// NodeExpandVolume This function is currently unused.
// common.DiskTypeFS disks do not require expansion on the node.
// common.DiskTypeSSD disks would require expansion on the node if they supported online expansion.
func (d *Node) NodeExpandVolume(_ context.Context, _ *csi.NodeExpandVolumeRequest) (
	*csi.NodeExpandVolumeResponse,
	error,
) {
	klog.Errorf("%s: NodeExpandVolume", common.ErrNotImplemented)

	return nil, status.Errorf(codes.Unimplemented, "%s: NodeExpandVolume", common.ErrNotImplemented)
}

func (d *Node) NodeGetCapabilities(_ context.Context, _ *csi.NodeGetCapabilitiesRequest) (
	*csi.NodeGetCapabilitiesResponse,
	error,
) {
	return &csi.NodeGetCapabilitiesResponse{
		Capabilities: d.Capabilities,
	}, nil
}

func (d *Node) NodeGetInfo(_ context.Context, _ *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	//nolint:lll // long names
	topologySegments := map[string]string{
		common.GetTopologyKey(d.PluginName, common.TopologyLocationKey):            d.HostInstance.Location,
		common.GetTopologyKey(d.PluginName, common.TopologySupportsSharedDisksKey): strconv.FormatBool(supportsFS(d.HostInstance)),
	}

	return &csi.NodeGetInfoResponse{
		NodeId:            d.HostInstance.Id,
		MaxVolumesPerNode: d.MaxVolumesPerNode,
		AccessibleTopology: &csi.Topology{
			Segments: topologySegments,
		},
	}, nil
}
