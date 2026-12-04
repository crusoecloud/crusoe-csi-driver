//nolint:testpackage // the test drives the unexported registry and the handler directly
package crusoe

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// gather exposes the registry's current exposition as text, the way the endpoint does.
func gather(t *testing.T) string {
	t.Helper()

	rec := httptest.NewRecorder()
	MetricsHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", http.NoBody))

	body, err := io.ReadAll(rec.Body)
	if err != nil {
		t.Fatalf("read exposition: %v", err)
	}

	return string(body)
}

// A collector registered by another package must appear in the exposition, which is the whole
// contract this mechanism offers.
func TestMetricsHandlerServesRegisteredCollectors(t *testing.T) {
	t.Parallel()

	// The endpoint owns this one itself, so a deployment can be checked before any feature metric
	// exists.
	if got := gather(t); !strings.Contains(got, "crusoe_csi_driver_build_info") {
		t.Errorf("exposition is missing the driver's own build_info:\n%s", got)
	}

	counter := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "crusoe_csi_driver_test_total",
		Help: "A test counter, registered to prove the seam works.",
	})
	if err := RegisterCollectors(counter); err != nil {
		t.Fatalf("register: %v", err)
	}
	counter.Inc()

	got := gather(t)
	if !strings.Contains(got, "crusoe_csi_driver_test_total") {
		t.Errorf("exposition is missing the registered collector:\n%s", got)
	}

	// A private registry keeps the Go and process collectors out. On a node plugin that runs once
	// per node, those are the whole cardinality cost of the endpoint.
	for _, unwanted := range []string{"go_goroutines", "go_memstats_", "process_cpu_seconds_total"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("exposition contains %q, which a private registry should exclude:\n%s", unwanted, got)
		}
	}
}

// A port of zero must not bind anything: the endpoint is opt-in.
func TestServeMetricsDisabled(t *testing.T) {
	t.Parallel()

	ServeMetrics(0)
}

// freePort returns a port that was free a moment ago. There is a race between closing it and the
// endpoint binding it, which is acceptable for a test that only needs one to be unused.
func freePort(t *testing.T) int {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("find a free port: %v", err)
	}

	tcpAddr, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listener address is %T, want *net.TCPAddr", listener.Addr())
	}
	port := tcpAddr.Port
	_ = listener.Close()

	return port
}

// The endpoint must serve over TCP, which is the only thing a scraper can use.
func TestServeMetricsServesOverTCP(t *testing.T) {
	t.Parallel()

	port := freePort(t)
	ServeMetrics(port)

	url := "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) + "/metrics"
	deadline := time.Now().Add(5 * time.Second)

	var status int
	for time.Now().Before(deadline) {
		resp, err := http.Get(url) //nolint:gosec,noctx // the URL is built from a local port, not user input
		if err == nil {
			status = resp.StatusCode
			_ = resp.Body.Close()

			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	if status != http.StatusOK {
		t.Fatalf("the endpoint answered %d on %s, want 200", status, url)
	}
}

// A port already in use must not stop the driver: the caller logs and carries on.
func TestServeMetricsBindFailureIsNotFatal(t *testing.T) {
	t.Parallel()

	held, err := net.Listen("tcp", "0.0.0.0:0") //nolint:gosec // a local test listener, not a service
	if err != nil {
		t.Fatalf("hold a port: %v", err)
	}
	defer func() { _ = held.Close() }()

	tcpAddr, ok := held.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("held address is %T, want *net.TCPAddr", held.Addr())
	}

	// ServeMetrics must return rather than panic or block when the port is taken.
	ServeMetrics(tcpAddr.Port)
}
