//nolint:testpackage // the tests set the unexported token client, retry pause and clock of the transport.
package crusoe

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	crusoeapi "github.com/crusoecloud/client-go/swagger/v1alpha5"
)

const (
	testAccessKey = "QUtJRA"                      // base64url, no padding
	testSecretKey = "c2VjcmV0LXNlY3JldA"          //nolint:gosec // a fake key for tests
	hmacStart     = "Bearer 1.0:" + testAccessKey // the HMAC header starts with this text
	jwtHeader     = "Bearer the-jwt"

	tokenBody      = `{"access_token":"the-jwt","token_type":"bearer","expires_in":3600}`
	shortLimit     = 300 * time.Millisecond
	oneLimitBudget = 1500 * time.Millisecond // well under 8 limits, well over one
	slowAnswer     = 3 * time.Second
	parallelCalls  = 8
)

// fakeAuthServer is a fake OAuth2 token endpoint (Hydra).
type fakeAuthServer struct {
	*httptest.Server
	last   *http.Request
	form   string
	mu     sync.Mutex
	calls  atomic.Int64
	status atomic.Int64 // status to return, 200 = give a token
	delay  atomic.Int64 // nanoseconds to wait before the answer
}

func newFakeAuthServer(t *testing.T) *fakeAuthServer {
	t.Helper()

	h := &fakeAuthServer{}
	h.status.Store(http.StatusOK)
	h.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.calls.Add(1)
		body := readBody(t, r)
		h.mu.Lock()
		h.last, h.form = r.Clone(context.Background()), body
		h.mu.Unlock()

		if d := h.delay.Load(); d > 0 {
			select {
			case <-time.After(time.Duration(d)):
			case <-r.Context().Done():
				return
			}
		}

		w.Header().Set("Content-Type", "application/json")
		if s := int(h.status.Load()); s != http.StatusOK {
			w.WriteHeader(s)
			writeBody(t, w, `{"error":"invalid_client"}`)

			return
		}
		writeBody(t, w, tokenBody)
	}))
	t.Cleanup(h.Close)

	return h
}

// fakeAPI is a fake Crusoe REST API. statusFor selects the status from the Authorization header.
type fakeAPI struct {
	*httptest.Server
	headers []string
	bodies  []string
	mu      sync.Mutex
}

func newFakeAPI(t *testing.T, statusFor func(authz string) int) *fakeAPI {
	t.Helper()

	g := &fakeAPI{}
	g.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readBody(t, r)
		authz := r.Header.Get("Authorization")
		g.mu.Lock()
		g.headers = append(g.headers, authz)
		g.bodies = append(g.bodies, body)
		g.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(statusFor(authz))
		writeBody(t, w, `{}`)
	}))
	t.Cleanup(g.Close)

	return g
}

func readBody(t *testing.T, r *http.Request) string {
	t.Helper()

	body, err := io.ReadAll(r.Body)
	if err != nil {
		t.Errorf("read request body: %v", err)
	}

	return string(body)
}

func writeBody(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()

	if _, err := w.Write([]byte(body)); err != nil {
		t.Errorf("write answer: %v", err)
	}
}

func always(status int) func(string) int { return func(string) int { return status } }

func isJWT(authz string) bool { return authz == jwtHeader }

func isHMAC(authz string) bool { return strings.HasPrefix(authz, hmacStart) }

// tokenFirst answers tokenStatus to the JWT and hmacStatus to the HMAC keys.
func tokenFirst(tokenStatus, hmacStatus int) func(string) int {
	return func(authz string) int {
		if isJWT(authz) {
			return tokenStatus
		}

		return hmacStatus
	}
}

type hookRecord struct {
	fallbacks   []string
	errs        []error
	tokenErrors []string
	mu          sync.Mutex
	success     int
}

func (r *hookRecord) hooks() AuthHooks {
	return AuthHooks{
		Success: func(*http.Request) {
			r.mu.Lock()
			r.success++
			r.mu.Unlock()
		},
		Fallback: func(_ *http.Request, reason string, err error) {
			r.mu.Lock()
			r.fallbacks = append(r.fallbacks, reason)
			r.errs = append(r.errs, err)
			r.mu.Unlock()
		},
		TokenError: func(_ *http.Request, reason string, _ error) {
			r.mu.Lock()
			r.tokenErrors = append(r.tokenErrors, reason)
			r.mu.Unlock()
		},
	}
}

func countReasons(reasons []string) map[string]int {
	got := map[string]int{}
	for _, reason := range reasons {
		got[reason]++
	}

	return got
}

// buildClient returns a client with no pause after a token failure: each request asks the
// auth server again.
func buildClient(t *testing.T, h *fakeAuthServer, rec *hookRecord, tokenTimeout time.Duration) *http.Client {
	t.Helper()

	return buildClientWithPause(t, h, rec, tokenTimeout, 0)
}

func buildClientWithPause(t *testing.T, h *fakeAuthServer, rec *hookRecord, tokenTimeout, retryPause time.Duration,
) *http.Client {
	t.Helper()

	tokenHTTP := h.Client()
	tokenHTTP.Timeout = tokenTimeout
	creds := ServiceAccountCredentials{
		ClientID: "cid", ClientSecret: "csecret", TokenURL: h.URL + "/oauth2/token", Audience: "aud-dev",
	}

	c, err := newServiceAccountHTTPClient(creds, testAccessKey, testSecretKey, rec.hooks(), tokenHTTP, retryPause)
	if err != nil {
		t.Fatalf("newServiceAccountHTTPClient: %v", err)
	}

	return c
}

// send sends one GET and returns the answer, or the error of the client.
func send(t *testing.T, c *http.Client, url string) (*http.Response, error) {
	t.Helper()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, http.NoBody)
	if err != nil {
		t.Errorf("new request: %v", err)

		return nil, fmt.Errorf("new request: %w", err)
	}

	resp, err := c.Do(req)
	if err != nil {
		return nil, err //nolint:wrapcheck // the test checks the error of the client itself
	}
	_ = resp.Body.Close()

	return resp, nil
}

func doGet(t *testing.T, c *http.Client, url string) *http.Response {
	t.Helper()

	resp, err := send(t, c, url)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}

	return resp
}

// sendParallel sends parallelCalls GETs at the same time and waits for all of them.
func sendParallel(t *testing.T, c *http.Client, url string) {
	t.Helper()

	var wg sync.WaitGroup
	for range parallelCalls {
		wg.Go(func() {
			_, _ = send(t, c, url) //nolint:errcheck // only the hooks and the fake servers are checked
		})
	}
	wg.Wait()
}

func TestServiceAccountValidToken(t *testing.T) {
	t.Parallel()

	h, rec := newFakeAuthServer(t), &hookRecord{}
	g := newFakeAPI(t, always(http.StatusOK))
	c := buildClient(t, h, rec, time.Second)

	for range 3 {
		if resp := doGet(t, c, g.URL+"/v1alpha5/x"); resp.StatusCode != http.StatusOK {
			t.Fatalf("status %d", resp.StatusCode)
		}
	}

	if n := h.calls.Load(); n != 1 {
		t.Errorf("token requests = %d, want 1 (the token stays in memory)", n)
	}
	if !slices.Equal(g.headers, []string{jwtHeader, jwtHeader, jwtHeader}) {
		t.Errorf("API got %v, want the JWT three times", g.headers)
	}
	if rec.success != 3 || len(rec.fallbacks) != 0 {
		t.Errorf("success=%d fallbacks=%v", rec.success, rec.fallbacks)
	}
}

// The token request: basic auth with the client credentials, audience in the form, no HMAC.
func TestServiceAccountTokenRequest(t *testing.T) {
	t.Parallel()

	h, rec := newFakeAuthServer(t), &hookRecord{}
	g := newFakeAPI(t, always(http.StatusOK))
	doGet(t, buildClient(t, h, rec, time.Second), g.URL+"/x")

	user, pass, ok := h.last.BasicAuth()
	if !ok || user != "cid" || pass != "csecret" {
		t.Errorf("token request basic auth = %q %q %v", user, pass, ok)
	}
	if !strings.Contains(h.form, "audience=aud-dev") || !strings.Contains(h.form, "grant_type=client_credentials") {
		t.Errorf("token form = %q", h.form)
	}
	if h.last.Header.Get(timestampHeader) != "" || isHMAC(h.last.Header.Get(authHeader)) {
		t.Errorf("the token request has an HMAC signature")
	}
}

func TestServiceAccountAuthServerRefuses(t *testing.T) {
	t.Parallel()

	for _, status := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden} {
		h, rec := newFakeAuthServer(t), &hookRecord{}
		h.status.Store(int64(status))
		g := newFakeAPI(t, always(http.StatusOK))

		if resp := doGet(t, buildClient(t, h, rec, time.Second), g.URL+"/x"); resp.StatusCode != http.StatusOK {
			t.Fatalf("status %d", resp.StatusCode)
		}
		if len(rec.fallbacks) != 1 || rec.fallbacks[0] != ReasonTokenRejected || rec.errs[0] == nil {
			t.Errorf("auth server %d: fallbacks=%v errs=%v", status, rec.fallbacks, rec.errs)
		}
		if !isHMAC(g.headers[0]) || rec.success != 0 {
			t.Errorf("auth server %d: API got %q, success=%d, want HMAC and no success", status, g.headers[0], rec.success)
		}
	}
}

// checkUnreachableNoFallback sends one request through an auth server that gives no usable
// answer, and checks that the request fails with no HMAC fallback. An auth server outage must
// not move the requests to the HMAC keys.
func checkUnreachableNoFallback(t *testing.T, c *http.Client, g *fakeAPI, rec *hookRecord) {
	t.Helper()

	if _, err := send(t, c, g.URL+"/x"); err == nil {
		t.Errorf("want the token error")
	}
	if len(rec.fallbacks) != 0 {
		t.Errorf("fallbacks=%v, want none", rec.fallbacks)
	}
	if !slices.Equal(rec.tokenErrors, []string{ReasonTokenServiceUnreachable}) {
		t.Errorf("token errors=%v, want one %s", rec.tokenErrors, ReasonTokenServiceUnreachable)
	}
	if len(g.headers) != 0 {
		t.Errorf("API got %v, want no request", g.headers)
	}
}

func TestServiceAccountAuthServerError(t *testing.T) {
	t.Parallel()

	h, rec := newFakeAuthServer(t), &hookRecord{}
	h.status.Store(http.StatusInternalServerError)
	g := newFakeAPI(t, always(http.StatusOK))
	checkUnreachableNoFallback(t, buildClient(t, h, rec, time.Second), g, rec)
}

func TestServiceAccountAuthServerSlow(t *testing.T) {
	t.Parallel()

	h, rec := newFakeAuthServer(t), &hookRecord{}
	h.delay.Store(int64(slowAnswer))
	g := newFakeAPI(t, always(http.StatusOK))
	c := buildClient(t, h, rec, shortLimit)

	start := time.Now()
	checkUnreachableNoFallback(t, c, g, rec)

	if d := time.Since(start); d > oneLimitBudget {
		t.Errorf("the request took %v, the limit is %v", d, shortLimit)
	}
}

func TestServiceAccountAuthServerDown(t *testing.T) {
	t.Parallel()

	h, rec := newFakeAuthServer(t), &hookRecord{}
	g := newFakeAPI(t, always(http.StatusOK))
	c := buildClient(t, h, rec, time.Second)
	h.Close()
	checkUnreachableNoFallback(t, c, g, rec)
}

func TestServiceAccountAuthServerComesBack(t *testing.T) {
	t.Parallel()

	h, rec := newFakeAuthServer(t), &hookRecord{}
	h.status.Store(http.StatusServiceUnavailable)
	g := newFakeAPI(t, always(http.StatusOK))
	c := buildClient(t, h, rec, time.Second)

	if _, err := send(t, c, g.URL+"/x"); err == nil {
		t.Errorf("want the token error while the auth server answers 503")
	}
	h.status.Store(http.StatusOK)
	doGet(t, c, g.URL+"/x")

	if len(g.headers) != 1 || !isJWT(g.headers[0]) {
		t.Errorf("headers=%v, want one JWT request", g.headers)
	}
	if rec.success != 1 || len(rec.fallbacks) != 0 || len(rec.tokenErrors) != 1 {
		t.Errorf("success=%d fallbacks=%v token errors=%v", rec.success, rec.fallbacks, rec.tokenErrors)
	}
}

func TestServiceAccountAPIRefusesToken(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		wantFallbacks []string
		tokenStatus   int
		hmacStatus    int
		wantStatus    int
	}{
		{"401 then HMAC 200", []string{ReasonUnauthorized}, http.StatusUnauthorized, http.StatusOK, http.StatusOK},
		{"403 then HMAC 200", []string{ReasonForbidden}, http.StatusForbidden, http.StatusOK, http.StatusOK},
		{"403 then HMAC 404", []string{ReasonForbidden}, http.StatusForbidden, http.StatusNotFound, http.StatusNotFound},
		{"403 from both: not about the token", nil, http.StatusForbidden, http.StatusForbidden, http.StatusForbidden},
		{"401 from both: no count", nil, http.StatusUnauthorized, http.StatusUnauthorized, http.StatusUnauthorized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h, rec := newFakeAuthServer(t), &hookRecord{}
			g := newFakeAPI(t, tokenFirst(tc.tokenStatus, tc.hmacStatus))

			resp := doGet(t, buildClient(t, h, rec, time.Second), g.URL+"/x")
			if resp.StatusCode != tc.wantStatus {
				t.Errorf("status=%d want %d", resp.StatusCode, tc.wantStatus)
			}
			if !slices.Equal(rec.fallbacks, tc.wantFallbacks) || rec.success != 0 {
				t.Errorf("fallbacks=%v success=%d, want %v and 0", rec.fallbacks, rec.success, tc.wantFallbacks)
			}
			if len(g.headers) != 2 || !isJWT(g.headers[0]) || !isHMAC(g.headers[1]) {
				t.Errorf("headers=%v, want JWT then HMAC", g.headers)
			}
		})
	}
}

// A 5xx from the API is not about the token: no second request.
func TestServiceAccountAPIServerError(t *testing.T) {
	t.Parallel()

	h, rec := newFakeAuthServer(t), &hookRecord{}
	g := newFakeAPI(t, always(http.StatusInternalServerError))

	resp := doGet(t, buildClient(t, h, rec, time.Second), g.URL+"/x")
	if resp.StatusCode != http.StatusInternalServerError || len(g.headers) != 1 || !isJWT(g.headers[0]) {
		t.Errorf("status=%d headers=%v, want one JWT request", resp.StatusCode, g.headers)
	}
	if len(rec.fallbacks) != 0 {
		t.Errorf("fallbacks=%v, want none", rec.fallbacks)
	}
}

func TestServiceAccountAPINoAnswer(t *testing.T) {
	t.Parallel()

	h, rec := newFakeAuthServer(t), &hookRecord{}
	g := newFakeAPI(t, always(http.StatusOK))
	c := buildClient(t, h, rec, time.Second)
	url := g.URL + "/x"
	g.Close()

	if _, err := send(t, c, url); err == nil {
		t.Fatalf("want an error")
	}
	if rec.success != 0 || len(rec.fallbacks) != 0 {
		t.Errorf("success=%d fallbacks=%v, want no hook", rec.success, rec.fallbacks)
	}
}

// The generated client must give a body that the HMAC attempt can send again, and the API
// client built by NewCrusoeClient must use the given HTTP client.
func TestServiceAccountGeneratedClientPOSTBody(t *testing.T) {
	t.Parallel()

	h, rec := newFakeAuthServer(t), &hookRecord{}
	g := newFakeAPI(t, tokenFirst(http.StatusUnauthorized, http.StatusOK))
	api := NewCrusoeClient(g.URL+"/v1alpha5", buildClient(t, h, rec, time.Second), "test")

	_, resp, err := api.DisksApi.CreateDisk(context.Background(),
		crusoeapi.DisksPostRequestV1Alpha5{Name: "disk-a", Size: "10GiB", Location: "us-east1-a"}, "project-1")
	if err != nil {
		t.Fatalf("CreateDisk: %v", err)
	}
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if len(g.bodies) != 2 || g.bodies[0] != g.bodies[1] || !strings.Contains(g.bodies[1], `"name":"disk-a"`) {
		t.Errorf("bodies=%q, want two equal complete bodies", g.bodies)
	}
	if !slices.Equal(rec.fallbacks, []string{ReasonUnauthorized}) {
		t.Errorf("fallbacks=%v", rec.fallbacks)
	}
}

func TestHMACHTTPClient(t *testing.T) {
	t.Parallel()

	g := newFakeAPI(t, always(http.StatusOK))
	doGet(t, NewHMACHTTPClient(testAccessKey, testSecretKey), g.URL+"/x")

	if !isHMAC(g.headers[0]) {
		t.Errorf("API got %q, want HMAC", g.headers[0])
	}
}

// NewCrusoeClient used to replace the transport of http.DefaultClient, which signed every other
// request of the process with the HMAC keys, the token request included.
func TestNewCrusoeClientLeavesDefaultClientAlone(t *testing.T) {
	t.Parallel()

	before := http.DefaultClient.Transport
	NewCrusoeClient("https://api.example/v1alpha5", NewHMACHTTPClient(testAccessKey, testSecretKey), "test")

	if http.DefaultClient.Transport != before {
		t.Errorf("NewCrusoeClient changed http.DefaultClient.Transport")
	}
}

func TestServiceAccountRefusedConfig(t *testing.T) {
	t.Parallel()

	cases := []struct {
		want  error
		name  string
		creds ServiceAccountCredentials
	}{
		{ErrNoClientSecret, "no client secret", ServiceAccountCredentials{ClientID: "cid"}},
		{
			ErrPartialEndpoints, "token URL only",
			//nolint:gosec // test fixture credentials, not real
			ServiceAccountCredentials{ClientID: "cid", ClientSecret: "s", TokenURL: "https://a/token"},
		},
		{
			ErrPartialEndpoints, "audience only",
			ServiceAccountCredentials{ClientID: "cid", ClientSecret: "s", Audience: "aud"},
		},
	}
	for _, tc := range cases {
		_, err := NewServiceAccountHTTPClient(tc.creds, testAccessKey, testSecretKey, AuthHooks{})
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: err=%v want %v", tc.name, err, tc.want)
		}
	}

	_, err := NewServiceAccountHTTPClient(
		//nolint:gosec // test fixture credentials, not real
		ServiceAccountCredentials{ClientID: "cid", ClientSecret: "s", TokenURL: "http://a/token", Audience: "aud"},
		testAccessKey, testSecretKey, AuthHooks{})
	if err == nil || !strings.Contains(err.Error(), "https") {
		t.Errorf("token URL without https: err=%v", err)
	}

	// Both empty: client-go uses its production defaults, and the build must pass.
	_, err = NewServiceAccountHTTPClient(ServiceAccountCredentials{ClientID: "cid", ClientSecret: "s"},
		testAccessKey, testSecretKey, AuthHooks{})
	if err != nil {
		t.Errorf("defaults: %v", err)
	}
}

// After a token failure, requests that wait for the token do not each ask the auth server.
func TestServiceAccountPauseParallelRequests(t *testing.T) {
	t.Parallel()

	h, rec := newFakeAuthServer(t), &hookRecord{}
	h.delay.Store(int64(slowAnswer))
	g := newFakeAPI(t, always(http.StatusOK))
	c := buildClientWithPause(t, h, rec, shortLimit, TokenRetryPause)

	start := time.Now()
	sendParallel(t, c, g.URL+"/x")

	// Without the pause, the requests take parallelCalls times the limit.
	if d := time.Since(start); d > oneLimitBudget {
		t.Errorf("%d requests took %v, want about one limit of %v", parallelCalls, d, shortLimit)
	}
	if n := h.calls.Load(); n != 1 {
		t.Errorf("auth server got %d token requests, want 1", n)
	}

	got := countReasons(rec.tokenErrors)
	if len(rec.tokenErrors) != parallelCalls || got[ReasonTokenServiceUnreachable] != 1 ||
		got[ReasonTokenRetryPaused] != parallelCalls-1 {

		t.Errorf("token errors=%v, want 1 unreachable and the rest paused", got)
	}
	if len(rec.fallbacks) != 0 || len(g.headers) != 0 {
		t.Errorf("fallbacks=%v API got %v, want no fallback and no request", rec.fallbacks, g.headers)
	}
}

// A refused client secret is asked for once per pause, not once per request.
func TestServiceAccountPauseRefusedCredentials(t *testing.T) {
	t.Parallel()

	h, rec := newFakeAuthServer(t), &hookRecord{}
	h.status.Store(http.StatusUnauthorized)
	g := newFakeAPI(t, always(http.StatusOK))
	c := buildClientWithPause(t, h, rec, time.Second, TokenRetryPause)

	for range 10 {
		doGet(t, c, g.URL+"/x")
	}

	if n := h.calls.Load(); n != 1 {
		t.Errorf("auth server got %d token requests, want 1", n)
	}
	if len(rec.fallbacks) != 10 || rec.fallbacks[0] != ReasonTokenRejected {
		t.Fatalf("fallbacks=%v, want 10 starting with %s", rec.fallbacks, ReasonTokenRejected)
	}

	for i, reason := range rec.fallbacks[1:] {
		if reason != ReasonTokenRetryPaused || !errors.Is(rec.errs[i+1], ErrTokenRetryPaused) {
			t.Errorf("fallback %d: reason=%q err=%v", i+1, reason, rec.errs[i+1])
		}
	}
}

// When the pause ends, the client asks the auth server again and uses the token.
func TestServiceAccountPauseEnds(t *testing.T) {
	t.Parallel()

	h, rec := newFakeAuthServer(t), &hookRecord{}
	h.status.Store(http.StatusServiceUnavailable)
	g := newFakeAPI(t, always(http.StatusOK))
	c := buildClientWithPause(t, h, rec, time.Second, TokenRetryPause)

	tr, ok := c.Transport.(*serviceAccountTransport)
	if !ok {
		t.Fatalf("transport is %T", c.Transport)
	}
	source, ok := tr.source.(*pausingTokenSource)
	if !ok {
		t.Fatalf("the token source is %T, want *pausingTokenSource", tr.source)
	}

	var clock atomic.Int64 // nanoseconds that the test adds to the time
	source.now = func() time.Time { return time.Now().Add(time.Duration(clock.Load())) }

	_, _ = send(t, c, g.URL+"/x") //nolint:errcheck // the token request fails, the pause starts
	h.status.Store(http.StatusOK)
	_, _ = send(t, c, g.URL+"/y") //nolint:errcheck // in the pause: no token request

	if n := h.calls.Load(); n != 1 {
		t.Errorf("auth server got %d token requests in the pause, want 1", n)
	}

	clock.Store(int64(TokenRetryPause + time.Second))
	doGet(t, c, g.URL+"/z") // after the pause: a new token request

	if n := h.calls.Load(); n != 2 {
		t.Errorf("auth server got %d token requests after the pause, want 2", n)
	}
	if len(g.headers) != 1 || !isJWT(g.headers[0]) {
		t.Errorf("headers=%v, want one JWT request", g.headers)
	}

	want := []string{ReasonTokenServiceUnreachable, ReasonTokenRetryPaused}
	if rec.success != 1 || len(rec.fallbacks) != 0 || !slices.Equal(rec.tokenErrors, want) {
		t.Errorf("success=%d fallbacks=%v token errors=%v, want 1, none and %v",
			rec.success, rec.fallbacks, rec.tokenErrors, want)
	}
}

// Requests in parallel during a token failure and after it: for the race detector.
func TestServiceAccountParallel(t *testing.T) {
	t.Parallel()

	h, rec := newFakeAuthServer(t), &hookRecord{}
	h.status.Store(http.StatusServiceUnavailable)
	g := newFakeAPI(t, always(http.StatusOK))
	c := buildClient(t, h, rec, time.Second)

	sendParallel(t, c, g.URL+"/x")
	h.status.Store(http.StatusOK)
	sendParallel(t, c, g.URL+"/x")

	if len(rec.tokenErrors) != parallelCalls || rec.success != parallelCalls || len(rec.fallbacks) != 0 {
		t.Errorf("token errors=%d success=%d fallbacks=%d, want %d, %d and 0",
			len(rec.tokenErrors), rec.success, len(rec.fallbacks), parallelCalls, parallelCalls)
	}
}

// buildClientNoHMAC returns a client with the service account and no HMAC keys.
func buildClientNoHMAC(t *testing.T, h *fakeAuthServer, rec *hookRecord) *http.Client {
	t.Helper()

	tokenHTTP := h.Client()
	tokenHTTP.Timeout = time.Second
	creds := ServiceAccountCredentials{
		ClientID: "cid", ClientSecret: "csecret", TokenURL: h.URL + "/oauth2/token", Audience: "aud-dev",
	}

	c, err := newServiceAccountHTTPClient(creds, "", "", rec.hooks(), tokenHTTP, TokenRetryPause)
	if err != nil {
		t.Fatalf("newServiceAccountHTTPClient: %v", err)
	}

	return c
}

// Without HMAC keys a token failure is the error of the request, and the API sees no request.
func TestServiceAccountNoHMACTokenFailure(t *testing.T) {
	t.Parallel()

	h, rec := newFakeAuthServer(t), &hookRecord{}
	h.status.Store(http.StatusUnauthorized)
	g := newFakeAPI(t, always(http.StatusOK))
	c := buildClientNoHMAC(t, h, rec)

	for range 2 {
		if _, err := send(t, c, g.URL+"/x"); err == nil {
			t.Fatalf("want the token error")
		}
	}

	if len(g.headers) != 0 {
		t.Errorf("API got %v, want no request", g.headers)
	}
	if n := h.calls.Load(); n != 1 {
		t.Errorf("auth server got %d token requests, want 1 (the second request is in the pause)", n)
	}
	if len(rec.fallbacks) != 0 || rec.success != 0 {
		t.Errorf("fallbacks=%v success=%d, want none", rec.fallbacks, rec.success)
	}
	if want := []string{ReasonTokenRejected, ReasonTokenRetryPaused}; !slices.Equal(rec.tokenErrors, want) {
		t.Errorf("token errors=%v, want %v", rec.tokenErrors, want)
	}
}

// Without HMAC keys a 401 or 403 answer to the token is the answer of the request.
func TestServiceAccountNoHMACAPIRefusesToken(t *testing.T) {
	t.Parallel()

	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		h, rec := newFakeAuthServer(t), &hookRecord{}
		g := newFakeAPI(t, tokenFirst(status, http.StatusOK))

		if resp := doGet(t, buildClientNoHMAC(t, h, rec), g.URL+"/x"); resp.StatusCode != status {
			t.Errorf("status=%d, want %d", resp.StatusCode, status)
		}
		if len(g.headers) != 1 || !isJWT(g.headers[0]) {
			t.Errorf("API got %v, want one JWT request", g.headers)
		}
		if len(rec.fallbacks) != 0 {
			t.Errorf("fallbacks=%v, want none", rec.fallbacks)
		}
	}
}

// Without HMAC keys a working token is used as usual.
func TestServiceAccountNoHMACValidToken(t *testing.T) {
	t.Parallel()

	h, rec := newFakeAuthServer(t), &hookRecord{}
	g := newFakeAPI(t, always(http.StatusOK))

	if resp := doGet(t, buildClientNoHMAC(t, h, rec), g.URL+"/x"); resp.StatusCode != http.StatusOK {
		t.Errorf("status=%d", resp.StatusCode)
	}
	if len(g.headers) != 1 || !isJWT(g.headers[0]) || rec.success != 1 {
		t.Errorf("headers=%v success=%d, want one JWT request and one success", g.headers, rec.success)
	}
}

// refuseFirstToken answers 401 to the JWT until the client has asked h for a second token, like
// an API that stops accepting a token before it expires. HMAC requests get 200.
func refuseFirstToken(h *fakeAuthServer) func(string) int {
	return func(authz string) int {
		if isJWT(authz) && h.calls.Load() < 2 {
			return http.StatusUnauthorized
		}

		return http.StatusOK
	}
}

// After a 401 the cached token is dropped: the next request gets a new token and works, also
// without HMAC keys.
func TestServiceAccountUnauthorizedGetsNewTokenNoHMAC(t *testing.T) {
	t.Parallel()

	h, rec := newFakeAuthServer(t), &hookRecord{}
	g := newFakeAPI(t, refuseFirstToken(h))
	c := buildClientNoHMAC(t, h, rec)

	if resp := doGet(t, c, g.URL+"/x"); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("first status=%d, want 401 (no HMAC keys to fall back to)", resp.StatusCode)
	}
	if resp := doGet(t, c, g.URL+"/y"); resp.StatusCode != http.StatusOK {
		t.Fatalf("second status=%d, want 200 with a new token", resp.StatusCode)
	}

	if n := h.calls.Load(); n != 2 {
		t.Errorf("token requests = %d, want 2 (the 401 drops the cached token)", n)
	}
	if rec.success != 1 || len(rec.fallbacks) != 0 {
		t.Errorf("success=%d fallbacks=%v, want 1 and none", rec.success, rec.fallbacks)
	}
}

// With HMAC keys the refused request uses them, and the next request uses a new token.
func TestServiceAccountUnauthorizedGetsNewTokenWithHMAC(t *testing.T) {
	t.Parallel()

	h, rec := newFakeAuthServer(t), &hookRecord{}
	g := newFakeAPI(t, refuseFirstToken(h))
	c := buildClientWithPause(t, h, rec, time.Second, TokenRetryPause)

	for range 2 {
		if resp := doGet(t, c, g.URL+"/x"); resp.StatusCode != http.StatusOK {
			t.Fatalf("status=%d, want 200", resp.StatusCode)
		}
	}

	if n := h.calls.Load(); n != 2 {
		t.Errorf("token requests = %d, want 2", n)
	}
	if len(g.headers) != 3 || !isJWT(g.headers[0]) || !isHMAC(g.headers[1]) || !isJWT(g.headers[2]) {
		t.Errorf("API got %v, want JWT, HMAC, JWT", g.headers)
	}
	if want := []string{ReasonUnauthorized}; rec.success != 1 || !slices.Equal(rec.fallbacks, want) {
		t.Errorf("success=%d fallbacks=%v, want 1 and %v", rec.success, rec.fallbacks, want)
	}
}

// A 403 means a missing role for the route, not a bad token: the token stays.
func TestServiceAccountForbiddenKeepsToken(t *testing.T) {
	t.Parallel()

	h, rec := newFakeAuthServer(t), &hookRecord{}
	g := newFakeAPI(t, tokenFirst(http.StatusForbidden, http.StatusOK))
	c := buildClientNoHMAC(t, h, rec)

	for range 3 {
		if resp := doGet(t, c, g.URL+"/x"); resp.StatusCode != http.StatusForbidden {
			t.Fatalf("status=%d, want 403", resp.StatusCode)
		}
	}

	if n := h.calls.Load(); n != 1 {
		t.Errorf("token requests = %d, want 1 (a 403 keeps the token)", n)
	}
}

// An API that refuses every token causes at most one new token per pause, not one per request.
func TestServiceAccountUnauthorizedNewTokenOncePerPause(t *testing.T) {
	t.Parallel()

	h, rec := newFakeAuthServer(t), &hookRecord{}
	g := newFakeAPI(t, tokenFirst(http.StatusUnauthorized, http.StatusOK))
	c := buildClientNoHMAC(t, h, rec)

	for range 4 {
		doGet(t, c, g.URL+"/x")
	}

	if n := h.calls.Load(); n != 2 {
		t.Errorf("token requests = %d, want 2 (the first token and one new token in the pause)", n)
	}
}
