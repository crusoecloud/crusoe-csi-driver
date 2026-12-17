package crusoe

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"k8s.io/klog/v2"

	"github.com/crusoecloud/crusoe-csi-driver/internal/common"
)

const (
	// metricsReadHeaderTimeout bounds how long a scraper may take to send its request headers.
	metricsReadHeaderTimeout = 5 * time.Second

	// metricsBindRetryDelay is how long to wait before retrying a bind that failed.
	metricsBindRetryDelay = 15 * time.Second

	// metricsBindAttempts bounds the retries. The overlap it exists for lasts seconds; anything
	// still holding the port after this long is a permanent conflict on the node, and retrying
	// forever would warn every 15 seconds for the life of the pod.
	metricsBindAttempts = 20
)

// metricsRegistry holds the metrics the driver exports. It is a private registry rather than the
// default one so the exposition carries nothing the driver does not own: the default registry's Go
// and process collectors add about 45 series per target, and this endpoint runs once per node, so
// that would be the whole cardinality cost of adding it.
//
//nolint:gochecknoglobals // a registry is process-wide state by nature
var metricsRegistry = prometheus.NewRegistry()

// buildInfo identifies the running driver. It is the one collector the endpoint owns itself, so the
// endpoint and the scrape can be verified before any feature metric exists: if
// crusoe_csi_driver_build_info arrives in the backend, export and collection both work.
//
//nolint:gochecknoglobals // prometheus collectors are registered once, process-wide
var buildInfo = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Name: "crusoe_csi_driver_build_info",
	Help: "Build information about the driver. Always 1; the label carries the version.",
}, []string{"version"})

//nolint:gochecknoinits // prometheus registration is a one-time process-wide side effect
func init() {
	metricsRegistry.MustRegister(buildInfo)
	buildInfo.WithLabelValues(common.PluginVersion).Set(1)
}

// MetricsHandler returns the handler that serves the driver's metrics.
func MetricsHandler() http.Handler {
	return promhttp.HandlerFor(metricsRegistry, promhttp.HandlerOpts{})
}

// RegisterCollectors adds collectors to the endpoint's registry. A package that owns metrics calls
// this once, from an init or from its constructor, so a registration failure is reported instead of
// panicking in an init.
func RegisterCollectors(collectors ...prometheus.Collector) error {
	for _, collector := range collectors {
		if err := metricsRegistry.Register(collector); err != nil {
			return fmt.Errorf("registering a metrics collector: %w", err)
		}
	}

	return nil
}

// metricsBindAllInterfaces is the default bind address.
const metricsBindAllInterfaces = "0.0.0.0"

// metricsServer is the endpoint currently serving, so a shutdown can close it and release the port.
//
//nolint:gochecknoglobals // one endpoint per process
var (
	metricsServerMu sync.Mutex
	metricsServer   *http.Server
)

// setMetricsServer records the serving endpoint, or clears it with nil.
func setMetricsServer(server *http.Server) {
	metricsServerMu.Lock()
	metricsServer = server
	metricsServerMu.Unlock()
}

// ShutdownMetrics stops the endpoint and releases its port, so the pod that replaces this one during
// a rolling update can bind immediately instead of waiting for the process to exit.
func ShutdownMetrics(ctx context.Context) {
	metricsServerMu.Lock()
	server := metricsServer
	metricsServerMu.Unlock()

	if server == nil {
		return
	}

	if err := server.Shutdown(ctx); err != nil {
		klog.Warningf("metrics endpoint did not shut down cleanly: %v", err)
	}
}

// metricsAddressEnvKey is the interface the endpoint binds. The default is every interface, which
// on the node plugins means the node's own, because the driver enters the host network namespace to
// mount. A deployment can narrow that to one address.
const metricsAddressEnvKey = "CRUSOE_METRICS_ADDRESS"

// metricsAddress returns the interface to bind, or the default when none is set.
func metricsAddress() string {
	if addr := strings.TrimSpace(os.Getenv(metricsAddressEnvKey)); addr != "" {
		return addr
	}

	return metricsBindAllInterfaces
}

// ServeMetrics starts the metrics endpoint on the configured address and port. A port of zero is a
// no-op, which only exists so a caller that has not decided a port yet does not bind anything.
//
// The bind address is not configurable on purpose: the endpoint exists to be scraped by an agent
// that reaches the pod, so it has to listen on every interface. The sidecars in the same pod bind
// loopback instead because nothing outside the pod needs them.
//
// It returns immediately. The bind is retried in the background, because a rolling update briefly
// runs the old and new node pod at once and both want the same host port: a single attempt would
// lose the endpoint for the life of the new pod, whereas retrying brings it up as soon as the old
// pod exits. A bind failure never stops the driver, which is the process doing the mounting.
func ServeMetrics(port int) {
	if port <= 0 {
		return
	}

	go serveMetrics(net.JoinHostPort(metricsAddress(), strconv.Itoa(port)), metricsBindRetryDelay, metricsBindAttempts)
}

// serveMetrics binds addr and serves until the process exits, retrying a failed bind up to
// attempts times. It returns after the server stops or the attempts run out, so a port that is
// permanently taken costs a bounded number of warnings and then nothing.
func serveMetrics(addr string, retryDelay time.Duration, attempts int) {
	mux := http.NewServeMux()
	mux.Handle("/metrics", MetricsHandler())

	for attempt := 1; ; attempt++ {
		listener, err := net.Listen("tcp", addr)
		if err != nil {
			if attempt >= attempts {
				klog.Errorf("metrics endpoint disabled, cannot listen on %s after %d attempts: %v",
					addr, attempts, err)

				return
			}

			klog.Warningf("metrics endpoint cannot listen on %s, retrying in %s: %v", addr, retryDelay, err)
			time.Sleep(retryDelay)

			continue
		}

		klog.Infof("Serving metrics on %s", addr)

		server := &http.Server{
			Handler:           mux,
			ReadHeaderTimeout: metricsReadHeaderTimeout,
		}
		setMetricsServer(server)

		if serveErr := server.Serve(listener); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			klog.Errorf("metrics endpoint stopped: %v", serveErr)
		}
		setMetricsServer(nil)

		return
	}
}
