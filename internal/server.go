package internal

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"

	"github.com/crusoecloud/crusoe-csi-driver/internal/common"
	"github.com/crusoecloud/crusoe-csi-driver/internal/controller"
	"github.com/crusoecloud/crusoe-csi-driver/internal/crusoe"
	"github.com/crusoecloud/crusoe-csi-driver/internal/node/fs"
	"github.com/crusoecloud/crusoe-csi-driver/internal/node/ssd"

	"k8s.io/mount-utils"
	"k8s.io/utils/exec"

	"github.com/crusoecloud/crusoe-csi-driver/internal/identity"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/spf13/viper"
	"google.golang.org/grpc"
	"k8s.io/klog/v2"

	crusoeapi "github.com/crusoecloud/client-go/swagger/v1alpha5"
)

func registerIdentity(grpcServer *grpc.Server, serveController bool) {
	capabilities := common.BaseIdentityCapabilities

	if serveController {
		capabilities = append(capabilities, &common.PluginCapabilityControllerService)
	}
	switch common.PluginDiskType {
	case common.DiskTypeFS:
		capabilities = append(capabilities, &common.PluginCapabilityVolumeExpansionOnline)
	case common.DiskTypeSSD:
		capabilities = append(capabilities, &common.PluginCapabilityVolumeExpansionOffline)
	default:
		// Switch is intended to be exhaustive, reaching this case is a bug
		panic(fmt.Sprintf(
			"Switch is intended to be exhaustive, %s is not a valid switch case", common.PluginDiskType))
	}
	csi.RegisterIdentityServer(grpcServer, &identity.Service{
		Capabilities:  capabilities,
		PluginName:    common.PluginName,
		PluginVersion: common.PluginVersion,
	})
}

func registerController(grpcServer *grpc.Server, hostInstance *crusoeapi.InstanceV1Alpha5, apiHTTPClient *http.Client) {
	capabilities := common.BaseControllerCapabilities

	csi.RegisterControllerServer(grpcServer, &controller.DefaultController{
		CrusoeClient:  newCrusoeClient(apiHTTPClient),
		HostInstance:  hostInstance,
		Capabilities:  capabilities,
		DiskType:      common.PluginDiskType,
		PluginName:    common.PluginName,
		PluginVersion: common.PluginVersion,
	})
}

// nodeVolumeLimit returns the volume limit the node plugin reports in NodeGetInfo.
// kubelet writes it to CSINode allocatable.count, which the scheduler enforces.
func nodeVolumeLimit(diskType common.DiskType) int64 {
	switch diskType {
	case common.DiskTypeSSD:
		return common.MaxSSDVolumesPerNode - 1 // Subtract 1 to allow for the OS/boot disk
	case common.DiskTypeFS:
		return common.MaxFSVolumesPerNode
	default:
		// Switch is intended to be exhaustive, reaching this case is a bug
		panic(fmt.Sprintf(
			"Switch is intended to be exhaustive, %s is not a valid switch case", diskType))
	}
}

func registerNode(grpcServer *grpc.Server, hostInstance *crusoeapi.InstanceV1Alpha5, apiHTTPClient *http.Client) error {
	// TODO: Add NodeExpandVolume capability once SSD online expansion is supported upstream
	capabilities := common.BaseNodeCapabilities
	maxVolumesPerNode := nodeVolumeLimit(common.PluginDiskType)
	var nodeServer csi.NodeServer

	switch common.PluginDiskType {
	case common.DiskTypeSSD:
		nodeServer = &ssd.Node{
			CrusoeClient:      newCrusoeClient(apiHTTPClient),
			CrusoeHTTPClient:  apiHTTPClient,
			Mounter:           mount.NewSafeFormatAndMount(mount.New(""), exec.New()),
			Resizer:           mount.NewResizeFs(exec.New()),
			CrusoeAPIEndpoint: viper.GetString(CrusoeAPIEndpointFlag),
			DiskType:          common.PluginDiskType,
			PluginName:        common.PluginName,
			PluginVersion:     common.PluginVersion,
			HostInstance:      hostInstance,
			Capabilities:      capabilities,
			MaxVolumesPerNode: maxVolumesPerNode,
		}
	case common.DiskTypeFS:
		overrideHost, overrideRemotePorts, err := fs.ParseNFSTargetOverride(viper.GetString(NFSTargetOverrideFlag))
		if err != nil {
			return fmt.Errorf("--%s: %w", NFSTargetOverrideFlag, err)
		}
		if overrideHost != "" {
			klog.Warningf("NFS target override is set: every fs volume on this node mounts host=%s remoteports=%s "+
				"and ignores the target from the disk API", overrideHost, overrideRemotePorts)
		}

		nodeServer = &fs.Node{
			CrusoeClient:      newCrusoeClient(apiHTTPClient),
			CrusoeHTTPClient:  apiHTTPClient,
			Mounter:           mount.NewSafeFormatAndMount(mount.New(""), exec.New()),
			Resizer:           mount.NewResizeFs(exec.New()),
			CrusoeAPIEndpoint: viper.GetString(CrusoeAPIEndpointFlag),
			NFSRemotePorts:    viper.GetString(NFSRemotePortsFlag),
			NFSHost:           viper.GetString(NFSHostFlag),
			NFSOverrideHost:   overrideHost,
			NFSOverridePorts:  overrideRemotePorts,
			DiskType:          common.PluginDiskType,
			PluginName:        common.PluginName,
			PluginVersion:     common.PluginVersion,
			HostInstance:      hostInstance,
			Capabilities:      capabilities,
			MaxVolumesPerNode: maxVolumesPerNode,
		}
	default:
		// Switch is intended to be exhaustive, reaching this case is a bug
		panic(fmt.Sprintf(
			"Switch is intended to be exhaustive, %s is not a valid switch case", common.PluginDiskType))
	}

	csi.RegisterNodeServer(grpcServer, nodeServer)

	return nil
}

func registerServices(grpcServer *grpc.Server, hostInstance *crusoeapi.InstanceV1Alpha5, apiHTTPClient *http.Client,
) error {
	serveIdentity := false
	serveController := false
	serveNode := false

	for _, service := range Services {
		switch service {
		case ServiceTypeIdentity:
			serveIdentity = true
		case ServiceTypeController:
			serveController = true
		case ServiceTypeNode:
			serveNode = true
		default:
			panic(fmt.Sprintf("Switch is intended to be exhaustive, %v is not a valid switch case", service))
		}
	}

	if serveIdentity {
		registerIdentity(grpcServer, serveController)
	}

	if serveController {
		registerController(grpcServer, hostInstance, apiHTTPClient)
	}

	if serveNode {
		return registerNode(grpcServer, hostInstance, apiHTTPClient)
	}

	return nil
}

// metricsPortEnvKey is the port the metrics endpoint binds. The deployment owns the number, so the
// chart that sets the scrape annotation and the driver that binds it read the same value instead of
// each carrying its own. Unset means no endpoint: an env var is ignored by an image that predates
// it, which is why this is not a flag.
const metricsPortEnvKey = "CRUSOE_METRICS_PORT"

// metricsPort returns the configured port, or 0 when none is set or the value is unusable.
func metricsPort() int {
	raw := os.Getenv(metricsPortEnvKey)
	if raw == "" {
		return 0
	}

	port, err := strconv.Atoi(raw)
	if err != nil || port <= 0 || port > 65535 {
		klog.Warningf("%s=%q is not a usable port, metrics endpoint disabled", metricsPortEnvKey, raw)

		return 0
	}

	return port
}

func Serve(rootCtx context.Context, rootCtxCancel context.CancelFunc, interruptChan <-chan os.Signal) error {
	// One HTTP client for every Crusoe API request of this process, so all of them share one
	// service account token. It refuses to start without any credentials.
	apiHTTPClient, err := newCrusoeAPIHTTPClientFromViper()
	if err != nil {
		return err
	}

	hostInstance, err := getHostInstance(rootCtx, apiHTTPClient)
	if err != nil {
		return fmt.Errorf("failed to get host instance: %w", err)
	}

	klog.Infof("Crusoe host instance ID: %v", hostInstance.Id)

	srv := grpc.NewServer(grpc.ConnectionTimeout(gracefulTimeoutDuration))
	if err = registerServices(srv, hostInstance, apiHTTPClient); err != nil {
		return fmt.Errorf("failed to register services: %w", err)
	}

	crusoe.ServeMetrics(metricsPort())
	listener, err := listen()
	if err != nil {
		return err
	}

	klog.Infof("Listening on socket: %s", listener.Addr())
	gRPCErrChan := make(chan error, 1)

	go func() {
		klog.Infof("Starting driver %s version %s", common.PluginName, common.PluginVersion)
		err = srv.Serve(listener)
		gRPCErrChan <- err
	}()

	select {
	case <-rootCtx.Done():
		klog.Infof("Root context cancelled")
	case <-interruptChan:
		klog.Infof("Received interrupt signal, shutting down")
		rootCtxCancel()
		shutdownMetrics()
	case gRPCErr := <-gRPCErrChan:
		rootCtxCancel()
		if gRPCErr != nil {
			if errors.Is(gRPCErr, grpc.ErrServerStopped) {
				klog.Infof("gRPC server stopped")
				gracefulStopWithTimeout(srv, gracefulTimeoutDuration)
				klog.Infof("Stopped driver %s version %s", common.PluginName, common.PluginVersion)

				return nil
			}
		}

		// An error has occurred, attempt to gracefully stop the gRPC server
		klog.Errorf("Received error from gRPC server: %s", gRPCErr)
		gracefulStopWithTimeout(srv, gracefulTimeoutDuration)
		klog.Infof("Stopped driver %s version %s", common.PluginName, common.PluginVersion)

		return gRPCErr
	}

	// Normal termination flow
	klog.Infof("Gracefully stopping driver %s version %s", common.PluginName, common.PluginVersion)
	shutdownMetrics()
	gracefulStopWithTimeout(srv, gracefulTimeoutDuration)
	klog.Infof("Stopped driver %s version %s", common.PluginName, common.PluginVersion)

	return nil
}
