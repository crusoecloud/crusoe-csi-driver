package common

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Keys the controller sets in ControllerPublishVolumeResponse.PublishContext for
// a shared (NFS) volume, and the node reads back in NodePublishVolume. The values
// come from the disk in the attach operation's result, so the node can mount
// without reading the disk itself (CRUSOE-65597). Kubernetes stores them in the
// VolumeAttachment's status.attachmentMetadata.
const (
	// PublishContextNFSDNSNameKey holds the disk's dns_name.
	PublishContextNFSDNSNameKey = "nfsDNSName"
	// PublishContextNFSVIPsKey holds the disk's vips, comma-separated.
	PublishContextNFSVIPsKey = "nfsVIPs"
	// PublishContextNFSMountOptionsKey holds the disk's mount_spec.options as a
	// JSON array. Absent when the disk has no mount_spec.
	PublishContextNFSMountOptionsKey = "nfsMountOptions"
)

var errDecodeMountOptions = errors.New("failed to decode NFS mount options from publish context")

// NFSMountInfo is the per-disk NFS data the controller hands to the node.
type NFSMountInfo struct {
	DNSName string
	VIPs    []string
	// MountOptions is nil when the disk has no mount_spec, so the node uses its
	// default options.
	MountOptions []string
}

// ToPublishContext encodes the info as publish context entries. Empty fields
// are left out, and an info with nothing set returns nil, so the node falls back
// to reading the disk.
func (m *NFSMountInfo) ToPublishContext() (map[string]string, error) {
	publishContext := map[string]string{}

	if m.DNSName != "" {
		publishContext[PublishContextNFSDNSNameKey] = m.DNSName
	}

	if len(m.VIPs) > 0 {
		publishContext[PublishContextNFSVIPsKey] = strings.Join(m.VIPs, ",")
	}

	if m.MountOptions != nil {
		encoded, err := json.Marshal(m.MountOptions)
		if err != nil {
			return nil, fmt.Errorf("failed to encode NFS mount options: %w", err)
		}
		publishContext[PublishContextNFSMountOptionsKey] = string(encoded)
	}

	if len(publishContext) == 0 {
		return nil, nil
	}

	return publishContext, nil
}

// NFSMountInfoFromPublishContext reads the entries ToPublishContext wrote.
// found is false when none of the keys is present: the controller sent nothing
// (an older controller, a disk that was already attached, or a disk without
// these fields), and the node should read the disk itself.
//
// A mount options value that does not decode is returned as an error alongside
// the rest of the info, so the caller can still use the DNS name and VIPs and
// fall back to its default options.
func NFSMountInfoFromPublishContext(publishContext map[string]string) (info NFSMountInfo, found bool, err error) {
	dnsName, hasDNSName := publishContext[PublishContextNFSDNSNameKey]
	vips, hasVIPs := publishContext[PublishContextNFSVIPsKey]
	options, hasOptions := publishContext[PublishContextNFSMountOptionsKey]

	if !hasDNSName && !hasVIPs && !hasOptions {
		return NFSMountInfo{}, false, nil
	}

	info.DNSName = dnsName

	if vips != "" {
		info.VIPs = strings.Split(vips, ",")
	}

	if hasOptions {
		var decoded []string
		if decodeErr := json.Unmarshal([]byte(options), &decoded); decodeErr != nil {
			return info, true, fmt.Errorf("%w: %w", errDecodeMountOptions, decodeErr)
		}
		info.MountOptions = decoded
	}

	return info, true, nil
}
