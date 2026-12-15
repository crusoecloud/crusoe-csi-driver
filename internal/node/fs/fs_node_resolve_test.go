package fs_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	crusoeapi "github.com/crusoecloud/client-go/swagger/v1alpha5"
	"github.com/crusoecloud/crusoe-csi-driver/internal/common"
	"github.com/crusoecloud/crusoe-csi-driver/internal/node/fs"
)

var errResolverDown = errors.New("resolver down")

// flagServer answers the two feature-flag endpoints the fs node consults, and
// counts hits to the secondary-cluster endpoint so a test can assert the legacy
// path is resolved at most once.
func flagServer(t *testing.T, ffUserspace, ffSecondary bool, secondaryHits *int32) *httptest.Server {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var enabled bool
		switch {
		case strings.HasSuffix(r.URL.Path, "is-using-userspace-dns-resolution"):
			enabled = ffUserspace
		case strings.HasSuffix(r.URL.Path, "is-using-secondary-cluster"):
			atomic.AddInt32(secondaryHits, 1)
			enabled = ffSecondary
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]bool{"enabled": enabled}); err != nil {
			t.Errorf("encode flag response: %v", err)
		}
	}))
	t.Cleanup(srv.Close)

	return srv
}

func newTestNode(srv *httptest.Server, location string) *fs.Node {
	return &fs.Node{
		CrusoeHTTPClient:  srv.Client(),
		CrusoeAPIEndpoint: srv.URL,
		HostInstance:      &crusoeapi.InstanceV1Alpha5{ProjectId: "proj-1", Location: location},
		NFSHost:           "10.0.0.2",
		NFSRemotePorts:    "10.0.0.2-10.0.0.9",
	}
}

// TestResolveNFSTarget_FFOffUsesLegacy: with the flag off, resolution takes the
// legacy path with no materialization — the configured host/ports are returned
// as-is.
//
//nolint:paralleltest // mutates package-level lookupIP via fs.SetLookupIP
func TestResolveNFSTarget_FFOffUsesLegacy(t *testing.T) {
	var secondaryHits int32
	node := newTestNode(flagServer(t, false, false, &secondaryHits), "some-other-location")

	host, ports := node.ResolveNFSTargetForTest(context.Background(), "", false, nil)
	if host != "10.0.0.2" || ports != "10.0.0.2-10.0.0.9" {
		t.Errorf("FF-off: host=%q ports=%q, want configured 10.0.0.2 / 10.0.0.2-10.0.0.9", host, ports)
	}
}

// TestResolveNFSTarget_FFOnMaterializeSuccess: with the flag on and no per-disk
// target, the legacy result (a "dns" target here) is materialized to explicit
// IPs.
//
//nolint:paralleltest // mutates package-level lookupIP via fs.SetLookupIP
func TestResolveNFSTarget_FFOnMaterializeSuccess(t *testing.T) {
	var secondaryHits int32
	node := newTestNode(flagServer(t, true, true, &secondaryHits), fs.DNSFallbackLocation)
	withStubLookupIP(t, func(_ context.Context, _, _ string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("1.2.3.4"), net.ParseIP("1.2.3.8")}, nil
	})

	host, ports := node.ResolveNFSTargetForTest(context.Background(), "", false, nil)
	if host != "1.2.3.4" || ports != "1.2.3.4-1.2.3.8" {
		t.Errorf("FF-on success: host=%q ports=%q, want 1.2.3.4 / 1.2.3.4-1.2.3.8", host, ports)
	}
}

// TestResolveNFSTarget_FFOnMaterializeFailureFallsBackOnce: with the flag on, if
// materialization fails the resolver falls back wholesale to the legacy target.
// The legacy path (and its secondary-cluster flag fetch) must run at most once.
//
//nolint:paralleltest // mutates package-level lookupIP via fs.SetLookupIP
func TestResolveNFSTarget_FFOnMaterializeFailureFallsBackOnce(t *testing.T) {
	var secondaryHits int32
	node := newTestNode(flagServer(t, true, true, &secondaryHits), fs.DNSFallbackLocation)
	withStubLookupIP(t, func(_ context.Context, _, _ string) ([]net.IP, error) {
		return nil, errResolverDown
	})

	host, ports := node.ResolveNFSTargetForTest(context.Background(), "", false, nil)
	if host != fs.CrusoeCloudDNSNFSHost || ports != fs.DNSRemotePorts {
		t.Errorf("FF-on fallback: host=%q ports=%q, want legacy %q / %q",
			host, ports, fs.CrusoeCloudDNSNFSHost, fs.DNSRemotePorts)
	}
	if n := atomic.LoadInt32(&secondaryHits); n != 1 {
		t.Errorf("secondary-cluster flag fetched %d times, want exactly 1 (legacy resolved once)", n)
	}
}

// TestResolveNFSTarget_PublishContextSkipsDiskLookup: with NFS mount info from
// the publish context, the target comes from it and the disk is never read (the
// test node has no API client, so a ListDisks call would panic).
//
//nolint:paralleltest // mutates package-level lookupIP via fs.SetLookupIP
func TestResolveNFSTarget_PublishContextSkipsDiskLookup(t *testing.T) {
	withStubLookupIP(t, func(_ context.Context, _, _ string) ([]net.IP, error) {
		t.Error("unexpected DNS lookup: the target comes from VIPs")

		return nil, errResolverDown
	})

	cases := []struct {
		mountInfo   *common.NFSMountInfo
		name        string
		wantHost    string
		wantPorts   string
		ffUserspace bool
	}{
		{
			name:        "FF on: VIPs first",
			mountInfo:   &common.NFSMountInfo{DNSName: "nfs.example.com", VIPs: []string{"10.1.0.1", "10.1.0.8"}},
			ffUserspace: true,
			wantHost:    "10.1.0.1",
			wantPorts:   "10.1.0.1-10.1.0.8",
		},
		{
			name:      "FF off: legacy prefers the DNS name",
			mountInfo: &common.NFSMountInfo{DNSName: "nfs.example.com", VIPs: []string{"10.1.0.1", "10.1.0.8"}},
			wantHost:  "nfs.example.com",
			wantPorts: fs.DNSRemotePorts,
		},
		{
			name:      "FF off: VIPs only",
			mountInfo: &common.NFSMountInfo{VIPs: []string{"10.1.0.1", "10.1.0.8"}},
			wantHost:  "10.1.0.1",
			wantPorts: "10.1.0.1-10.1.0.8",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var secondaryHits int32
			node := newTestNode(flagServer(t, tc.ffUserspace, false, &secondaryHits), "some-other-location")

			host, ports := node.ResolveNFSTargetForTest(context.Background(), "vol-1", true, tc.mountInfo)
			if host != tc.wantHost || ports != tc.wantPorts {
				t.Errorf("host=%q ports=%q, want %q / %q", host, ports, tc.wantHost, tc.wantPorts)
			}
		})
	}
}

// TestResolveNFSTarget_PublishContextOptionsOnlyReadsDisk: a publish context
// with mount options but no DNS name or VIPs carries no target, so the node
// still reads the disk for its target instead of falling to the defaults.
//
//nolint:paralleltest // mutates package-level lookupIP via fs.SetLookupIP
func TestResolveNFSTarget_PublishContextOptionsOnlyReadsDisk(t *testing.T) {
	withStubLookupIP(t, func(_ context.Context, _, _ string) ([]net.IP, error) {
		t.Error("unexpected DNS lookup: the target comes from the disk's VIPs")

		return nil, errResolverDown
	})

	var listDisksHits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var body interface{} = map[string]bool{"enabled": false}
		if strings.HasSuffix(r.URL.Path, "/storage/disks") {
			atomic.AddInt32(&listDisksHits, 1)
			body = map[string][]crusoeapi.DiskV1Alpha5{"items": {{Id: "vol-1", Vips: []string{"10.1.0.1", "10.1.0.8"}}}}
		}
		if err := json.NewEncoder(w).Encode(body); err != nil {
			t.Errorf("encode response: %v", err)
		}
	}))
	t.Cleanup(srv.Close)

	node := newTestNode(srv, "some-other-location")
	cfg := crusoeapi.NewConfiguration()
	cfg.BasePath = srv.URL
	cfg.HTTPClient = srv.Client()
	node.CrusoeClient = crusoeapi.NewAPIClient(cfg)

	host, ports := node.ResolveNFSTargetForTest(context.Background(), "vol-1", true,
		&common.NFSMountInfo{MountOptions: []string{"vers=3"}})
	if host != "10.1.0.1" || ports != "10.1.0.1-10.1.0.8" {
		t.Errorf("host=%q ports=%q, want the disk's VIPs 10.1.0.1 / 10.1.0.1-10.1.0.8", host, ports)
	}
	if n := atomic.LoadInt32(&listDisksHits); n != 1 {
		t.Errorf("ListDisks called %d times, want 1", n)
	}
}
