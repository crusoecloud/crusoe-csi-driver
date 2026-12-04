package crusoe

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"k8s.io/klog/v2"

	"github.com/crusoecloud/crusoe-csi-driver/internal/common"
)

// metricsReadHeaderTimeout bounds how long a scraper may take to send its request headers.
const metricsReadHeaderTimeout = 5 * time.Second

// metricsRegistry holds the metrics the driver exports. It is a private registry rather than the
// default one so the exposition carries nothing the driver does not own: the default registry's Go
// and process collectors add about 45 series per target, and this endpoint runs once per node, so
// that would be the whole cardinality cost of adding it.
//
//nolint:gochecknoglobals // a registry is process-wide state by nature
var metricsRegistry = prometheus.NewRegistry()

// MetricsRegistry is the registry the endpoint serves. A package that exports metrics registers its
// collectors into it, normally from an init. Registering here rather than with the prometheus
// package's default registry is what keeps the Go and process collectors out of the exposition.
func MetricsRegistry() *prometheus.Registry {
	return metricsRegistry
}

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

// ServeMetrics starts the metrics endpoint on 0.0.0.0:port. A port of zero disables it.
//
// The bind address is not configurable on purpose: the endpoint exists to be scraped by an agent
// that reaches the pod, so it has to listen on every interface. The sidecars in the same pod bind
// loopback instead because nothing outside the pod needs them.
//
// A failure to bind is logged and does not stop the driver. During a rolling update the old and new
// node pod briefly run at once and hold the same host port, and losing the metric for that window is
// better than crash-looping the container that is doing the mounting.
func ServeMetrics(port int) {
	if port <= 0 {
		return
	}

	addr := net.JoinHostPort("0.0.0.0", strconv.Itoa(port))

	listener, err := net.Listen("tcp", addr)
	if err != nil {
		klog.Warningf("metrics endpoint disabled, cannot listen on %s: %v", addr, err)

		return
	}

	mux := http.NewServeMux()
	mux.Handle("/metrics", MetricsHandler())

	server := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: metricsReadHeaderTimeout,
	}

	go func() {
		klog.Infof("Serving metrics on %s", addr)

		if serveErr := server.Serve(listener); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			klog.Errorf("metrics endpoint stopped: %v", serveErr)
		}
	}()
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
