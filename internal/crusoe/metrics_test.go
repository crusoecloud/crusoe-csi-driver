//nolint:testpackage // the test drives the unexported registry, the handler and the retry loop
package crusoe

import (
	"fmt"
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

const (
	// retryProbeDelay is short enough to keep the retry test quick and long enough that a retry
	// never races the assertion that the endpoint is still down.
	retryProbeDelay = 50 * time.Millisecond

	// retryProbeTimeout bounds a single request to a socket that is listening but not answering.
	retryProbeTimeout = 500 * time.Millisecond

	// retryProbeDeadline bounds how long the endpoint may take to appear once the port is free.
	retryProbeDeadline = 5 * time.Second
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

// The endpoint owns build_info itself, so a deployment can be checked before any feature metric
// exists, and a collector another package registers must appear alongside it.
func TestMetricsHandlerServesRegisteredCollectors(t *testing.T) {
	t.Parallel()

	got0 := gather(t)
	if !strings.Contains(got0, "crusoe_csi_driver_build_info") {
		t.Errorf("exposition is missing the driver's own build_info:\n%s", got0)
	}

	// The value matters as much as the series. A build_info of 0 is present and meaningless, which
	// is the failure mode that makes a cluster look instrumented while telling you nothing.
	if !strings.Contains(got0, "crusoe_csi_driver_build_info{version=") {
		t.Errorf("build_info has no version label:\n%s", got0)
	}
	for _, line := range strings.Split(got0, "\n") {
		if strings.HasPrefix(line, "crusoe_csi_driver_build_info{") && !strings.HasSuffix(line, " 1") {
			t.Errorf("build_info does not read 1: %q", line)
		}
	}

	// A unique name, because the registry is process-wide: a fixed name would make a second run in
	// the same process fail with a duplicate-registration error.
	name := fmt.Sprintf("crusoe_csi_driver_test_total_%d", time.Now().UnixNano())
	counter := prometheus.NewCounter(prometheus.CounterOpts{
		Name: name,
		Help: "A test counter, registered to prove the seam works.",
	})
	if err := RegisterCollectors(counter); err != nil {
		t.Fatalf("register: %v", err)
	}
	counter.Inc()

	got := gather(t)
	if !strings.Contains(got, name) {
		t.Errorf("exposition is missing the registered collector %q:\n%s", name, got)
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

// getMetrics returns the status of one request to the endpoint, or an error if it did not answer.
func getMetrics(url string) (int, error) {
	client := &http.Client{Timeout: retryProbeTimeout}

	//nolint:noctx // a bounded client timeout, not a caller context
	resp, err := client.Get(url)
	if err != nil {
		return 0, err //nolint:wrapcheck // the caller only needs to know it failed
	}
	_ = resp.Body.Close()

	return resp.StatusCode, nil
}

// The endpoint must serve over TCP, which is the only thing a scraper can use.
func TestServeMetricsServesOverTCP(t *testing.T) {
	t.Parallel()

	port := freePort(t)
	ServeMetrics(port)

	url := "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) + "/metrics"
	deadline := time.Now().Add(retryProbeDeadline)

	for time.Now().Before(deadline) {
		if status, err := getMetrics(url); err == nil {
			if status != http.StatusOK {
				t.Fatalf("the endpoint answered %d, want 200", status)
			}

			return
		}
		time.Sleep(retryProbeDelay)
	}

	t.Fatalf("the endpoint never answered on %s", url)
}

// A port held by another process, which is what the old node pod is during a rolling update, must
// not disable the endpoint for the pod's whole life. Once the holder exits, the endpoint has to
// come up on its own.
func TestServeMetricsRetriesUntilThePortIsFree(t *testing.T) {
	t.Parallel()

	held, err := net.Listen("tcp", "0.0.0.0:0") //nolint:gosec // a local test listener
	if err != nil {
		t.Fatalf("hold a port: %v", err)
	}

	tcpAddr, ok := held.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("held address is %T, want *net.TCPAddr", held.Addr())
	}
	port := tcpAddr.Port
	url := "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) + "/metrics"

	go serveMetrics(net.JoinHostPort("0.0.0.0", strconv.Itoa(port)), retryProbeDelay, 40)

	// While the holder is up the endpoint cannot bind, so it must not answer.
	time.Sleep(retryProbeDelay * 3)

	if status, err := getMetrics(url); err == nil {
		t.Fatalf("the endpoint answered %d while the port was held", status)
	}

	// Release the port, the way the old pod exiting does.
	_ = held.Close()

	deadline := time.Now().Add(retryProbeDeadline)

	for time.Now().Before(deadline) {
		if status, err := getMetrics(url); err == nil {
			if status != http.StatusOK {
				t.Fatalf("the endpoint answered %d after the port was released, want 200", status)
			}

			return
		}
		time.Sleep(retryProbeDelay)
	}

	t.Fatalf("the endpoint never came up after %s was released", url)
}

// The endpoint binds every interface by default, which on the node plugins means the node's own
// because the driver enters the host network namespace. A deployment can narrow it.
func TestMetricsAddress(t *testing.T) {
	if got := metricsAddress(); got != metricsBindAllInterfaces {
		t.Errorf("default address = %q, want %q", got, metricsBindAllInterfaces)
	}

	t.Setenv(metricsAddressEnvKey, " 172.27.74.241 ")

	if got := metricsAddress(); got != "172.27.74.241" {
		t.Errorf("address = %q, want the trimmed override", got)
	}

	t.Setenv(metricsAddressEnvKey, "   ")

	if got := metricsAddress(); got != metricsBindAllInterfaces {
		t.Errorf("blank override = %q, want the default", got)
	}
}
