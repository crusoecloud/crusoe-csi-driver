//nolint:testpackage // newCrusoeAPIHTTPClient and the viper settings are unexported.
package internal

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/viper"

	"github.com/crusoecloud/crusoe-csi-driver/internal/crusoe"
)

const (
	testAccessKey = "QUtJRA"
	testSecretKey = "c2VjcmV0LXNlY3JldA" //nolint:gosec // a fake key for tests
)

// authorizationSent returns the Authorization header that client sends. The token URL in these
// tests points at a closed port, so a service account client falls back to the HMAC keys; the
// header alone cannot tell the two clients apart, so the test also checks the transport type.
func authorizationSent(t *testing.T, client *http.Client) string {
	t.Helper()

	var got string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(api.Close)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, api.URL+"/x", http.NoBody)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	_ = resp.Body.Close()

	return got
}

// requestError sends one GET to a test API through client and returns the error of the client.
func requestError(t *testing.T, client *http.Client) error {
	t.Helper()

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(api.Close)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, api.URL+"/x", http.NoBody)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err //nolint:wrapcheck // the test checks the error of the client itself
	}
	_ = resp.Body.Close()

	return nil
}

func isHMACOnly(client *http.Client) bool {
	_, ok := client.Transport.(crusoe.AuthenticatingTransport)

	return ok
}

func TestNewCrusoeAPIHTTPClient(t *testing.T) {
	t.Parallel()

	const closedTokenURL = "https://127.0.0.1:1/oauth2/token" //nolint:gosec // a closed port, not a credential

	cases := []struct {
		name     string
		creds    crusoe.ServiceAccountCredentials
		wantHMAC bool
	}{
		{"no client ID: HMAC only", crusoe.ServiceAccountCredentials{}, true},
		{
			"client ID without secret: refused, HMAC only",
			crusoe.ServiceAccountCredentials{ClientID: "cid"},
			true,
		},
		{
			"token URL without audience: refused, HMAC only",
			crusoe.ServiceAccountCredentials{ClientID: "cid", ClientSecret: "s", TokenURL: closedTokenURL},
			true,
		},
		{
			"token URL without https: refused, HMAC only",
			//nolint:gosec // test fixture credentials, not real
			crusoe.ServiceAccountCredentials{
				ClientID: "cid", ClientSecret: "s", TokenURL: "http://127.0.0.1:1/token", Audience: "aud",
			},
			true,
		},
		{
			"full settings: service account first",
			crusoe.ServiceAccountCredentials{
				ClientID: "cid", ClientSecret: "s", TokenURL: closedTokenURL, Audience: "aud",
			},
			false,
		},
		{
			"client ID and secret only: production defaults, service account first",
			crusoe.ServiceAccountCredentials{ClientID: "cid", ClientSecret: "s"},
			false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			client, err := newCrusoeAPIHTTPClient(tc.creds, testAccessKey, testSecretKey)
			if err != nil {
				t.Fatalf("newCrusoeAPIHTTPClient: %v", err)
			}
			if got := isHMACOnly(client); got != tc.wantHMAC {
				t.Errorf("HMAC only = %v, want %v (transport %T)", got, tc.wantHMAC, client.Transport)
			}
			switch {
			case tc.wantHMAC:
				if got := authorizationSent(t, client); !strings.HasPrefix(got, "Bearer 1.0:"+testAccessKey) {
					t.Errorf("Authorization = %q, want the HMAC signature", got)
				}
			case tc.creds.TokenURL == closedTokenURL:
				// An auth server that does not answer is an outage, not a reason to use the HMAC
				// keys: the request fails and never reaches the API.
				if err := requestError(t, client); err == nil {
					t.Errorf("want the token error, the auth server is down")
				}
			}
		})
	}
}

// Without HMAC keys the driver needs usable service account settings, or it does not start.
func TestNewCrusoeAPIHTTPClientWithoutHMAC(t *testing.T) {
	t.Parallel()

	saOnly := crusoe.ServiceAccountCredentials{ClientID: "cid", ClientSecret: "s"}

	cases := []struct {
		wantErr   error
		name      string
		accessKey string
		secretKey string
		creds     crusoe.ServiceAccountCredentials
	}{
		{errNoCredentials, "no credentials at all", "", "", crusoe.ServiceAccountCredentials{}},
		{errNoCredentials, "access key without secret key", testAccessKey, "", crusoe.ServiceAccountCredentials{}},
		{errNoCredentials, "secret key without access key", "", testSecretKey, crusoe.ServiceAccountCredentials{}},
		{
			errServiceAccountRefusedNoHMAC, "client ID without secret, no HMAC keys", "", "",
			crusoe.ServiceAccountCredentials{ClientID: "cid"},
		},
		{nil, "service account only", "", "", saOnly},
		{nil, "service account and half the HMAC keys: no fallback", testAccessKey, "", saOnly},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			client, err := newCrusoeAPIHTTPClient(tc.creds, tc.accessKey, tc.secretKey)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err=%v, want %v", err, tc.wantErr)
			}
			if tc.wantErr != nil {
				return
			}
			if client == nil {
				t.Fatalf("client is nil, want the service account client")
			}
			if isHMACOnly(client) {
				t.Errorf("transport %T, want the service account client", client.Transport)
			}
		})
	}
}

// The settings come from the environment variables that the chart sets, with the newline that a
// Secret value can end with removed. Not parallel: it sets the environment and the global viper.
func TestServiceAccountCredentialsFromEnv(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	viper.AutomaticEnv()
	viper.SetEnvKeyReplacer(strings.NewReplacer("-", "_"))

	t.Setenv("CRUSOE_CLIENT_ID", "cid\n")
	t.Setenv("CRUSOE_CLIENT_SECRET", " csecret ")
	t.Setenv("CRUSOE_TOKEN_URL", "https://auth.dev.example/oauth2/token\n")
	t.Setenv("CRUSOE_AUDIENCE", "https://api.dev.example")

	//nolint:gosec // test fixture credentials, not real
	want := crusoe.ServiceAccountCredentials{
		ClientID:     "cid",
		ClientSecret: "csecret",
		TokenURL:     "https://auth.dev.example/oauth2/token",
		Audience:     "https://api.dev.example",
	}
	if got := serviceAccountCredentialsFromViper(); got != want {
		t.Errorf("credentials = %+v, want %+v", got, want)
	}
	if got := envName(CrusoeClientIDFlag); got != "CRUSOE_CLIENT_ID" {
		t.Errorf("envName = %q", got)
	}
}
