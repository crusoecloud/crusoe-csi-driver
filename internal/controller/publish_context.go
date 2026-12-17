package controller

import (
	"context"
	"encoding/json"

	crusoeapi "github.com/crusoecloud/client-go/swagger/v1alpha5"
	"k8s.io/klog/v2"

	"github.com/crusoecloud/crusoe-csi-driver/internal/common"
	"github.com/crusoecloud/crusoe-csi-driver/internal/crusoe"
)

// nfsPublishContext builds the publish context for volumeID from a completed
// attach operation's result. It returns nil when the result cannot be read, does not
// list the disk, or the disk has none of the fields (a block disk, or a shared
// volume the API returned no mount data for). The node then reads the disk
// itself, so none of these cases fails the publish.
func nfsPublishContext(op *crusoeapi.Operation, volumeID string) map[string]string {
	if op == nil || op.Result == nil {
		klog.Infof("attach result for volume %s is empty, publishing without NFS mount info", volumeID)

		return nil
	}

	encoded, err := json.Marshal(op.Result)
	if err != nil {
		klog.Warningf("failed to encode attach result for volume %s, publishing without NFS mount info: %s",
			volumeID, err)

		return nil
	}

	// The operation result is untyped in client-go; it holds the VM.
	var instance crusoeapi.InstanceV1Alpha5
	if err = json.Unmarshal(encoded, &instance); err != nil {
		klog.Warningf("failed to decode attach result for volume %s, publishing without NFS mount info: %s",
			volumeID, err)

		return nil
	}

	for i := range instance.Disks {
		disk := &instance.Disks[i]
		if disk.Id != volumeID {
			continue
		}

		return buildNFSPublishContext(volumeID, disk.DnsName, disk.Vips, disk.MountSpec)
	}

	klog.Infof("attach result does not list volume %s, publishing without NFS mount info", volumeID)

	return nil
}

// attachedDiskPublishContext builds the publish context for a disk that is
// already attached to the node, from the disk read from the API. This is the
// path a retried ControllerPublishVolume takes after the first call's attach
// outlived its wait, and Kubernetes stores whatever it returns for the life of
// the VolumeAttachment. It returns nil for block disks and when the disk cannot
// be read; the node then reads the disk itself.
func (d *DefaultController) attachedDiskPublishContext(ctx context.Context, volumeID string) map[string]string {
	if d.DiskType != common.DiskTypeFS {
		return nil
	}

	disk, err := crusoe.FindDiskByIDFallible(ctx, d.CrusoeClient, d.HostInstance.ProjectId, volumeID)
	if err != nil {
		klog.Warningf("failed to read already-attached disk %s, publishing without NFS mount info: %s",
			volumeID, err)

		return nil
	}

	return buildNFSPublishContext(volumeID, disk.DnsName, disk.Vips, disk.MountSpec)
}

// buildNFSPublishContext encodes a disk's NFS mount data as the publish
// context, or returns nil when it has none or cannot be encoded.
func buildNFSPublishContext(
	volumeID, dnsName string, vips []string, mountSpec *crusoeapi.MountSpecV1Alpha5,
) map[string]string {
	info := common.NFSMountInfo{DNSName: dnsName, VIPs: vips}
	if mountSpec != nil {
		info.MountOptions = mountSpec.Options
	}

	publishContext, err := info.ToPublishContext()
	if err != nil {
		klog.Warningf("failed to build publish context for volume %s, publishing without NFS mount info: %s",
			volumeID, err)

		return nil
	}

	klog.Infof("publish context for volume %s: %v", volumeID, publishContext)

	return publishContext
}
