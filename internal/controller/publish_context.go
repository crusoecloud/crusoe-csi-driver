package controller

import (
	"encoding/json"

	crusoeapi "github.com/crusoecloud/client-go/swagger/v1alpha5"
	"k8s.io/klog/v2"

	"github.com/crusoecloud/crusoe-csi-driver/internal/common"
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

		info := common.NFSMountInfo{DNSName: disk.DnsName, VIPs: disk.Vips}
		if disk.MountSpec != nil {
			info.MountOptions = disk.MountSpec.Options
		}

		publishContext, encodeErr := info.ToPublishContext()
		if encodeErr != nil {
			klog.Warningf("failed to build publish context for volume %s, publishing without NFS mount info: %s",
				volumeID, encodeErr)

			return nil
		}

		klog.Infof("publish context for volume %s: %v", volumeID, publishContext)

		return publishContext
	}

	klog.Infof("attach result does not list volume %s, publishing without NFS mount info", volumeID)

	return nil
}
