package internal

import (
	"net/http"
	"strings"
	"sync"

	"github.com/spf13/viper"
	"k8s.io/klog/v2"

	"github.com/crusoecloud/crusoe-csi-driver/internal/crusoe"
)

// crusoeAPIHTTPClient returns the one HTTP client that every Crusoe API request of this process
// uses. It is built on the first call, after the flags and the environment are read, so all
// callers share one token and one pause after a token failure.
//
//nolint:gochecknoglobals // one client per process, built once
var crusoeAPIHTTPClient = sync.OnceValue(func() *http.Client {
	return newCrusoeAPIHTTPClient(
		serviceAccountCredentialsFromViper(),
		viper.GetString(CrusoeAccessKeyFlag),
		viper.GetString(CrusoeSecretKeyFlag),
	)
})

func serviceAccountCredentialsFromViper() crusoe.ServiceAccountCredentials {
	// A Secret value can end with a newline. Remove it, or the auth server refuses the value.
	return crusoe.ServiceAccountCredentials{
		ClientID:     strings.TrimSpace(viper.GetString(CrusoeClientIDFlag)),
		ClientSecret: strings.TrimSpace(viper.GetString(CrusoeClientSecretFlag)),
		TokenURL:     strings.TrimSpace(viper.GetString(CrusoeTokenURLFlag)),
		Audience:     strings.TrimSpace(viper.GetString(CrusoeAudienceFlag)),
	}
}

// newCrusoeAPIHTTPClient returns the HTTP client for the Crusoe API. Without a client ID it signs
// with the HMAC keys only. With a client ID it sends the service account token first and uses the
// HMAC keys as a fallback. Service account settings that the client refuses (a client ID without a
// client secret, or only one of token URL and audience) are logged as an error and the client signs
// with the HMAC keys only: a broken Secret must not stop volume operations that the HMAC keys can do.
func newCrusoeAPIHTTPClient(creds crusoe.ServiceAccountCredentials, accessKey, secretKey string) *http.Client {
	if creds.ClientID == "" {
		klog.Infof("Crusoe API authentication: HMAC keys only (%s is not set)", envName(CrusoeClientIDFlag))

		return crusoe.NewHMACHTTPClient(accessKey, secretKey)
	}

	logger := &authLogger{}

	client, err := crusoe.NewServiceAccountHTTPClient(creds, accessKey, secretKey, crusoe.AuthHooks{
		Success:  logger.success,
		Fallback: logger.fallback,
	})
	if err != nil {
		klog.Errorf("Crusoe API authentication: service account settings refused, using HMAC keys only: %v", err)

		return crusoe.NewHMACHTTPClient(accessKey, secretKey)
	}

	tokenURL := creds.TokenURL
	if tokenURL == "" {
		tokenURL = "the production default"
	}

	klog.Infof("Crusoe API authentication: service account %s first, HMAC keys as fallback (token URL: %s)",
		creds.ClientID, tokenURL)

	return client
}

// authDebugLogLevel is the klog level of the line for each request in the pause after a token
// failure.
const authDebugLogLevel = 4

// envName returns the environment variable that viper reads for a flag.
func envName(flag string) string {
	return strings.ToUpper(strings.ReplaceAll(flag, "-", "_"))
}

// authLogger writes one line each time the way requests are authenticated changes, so the log
// shows when the driver moves between the token and the HMAC keys without a line per request.
type authLogger struct {
	mode string // "" before the first request, "token", or the reason of the last fallback
	mu   sync.Mutex
}

func (l *authLogger) success(req *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.mode != "token" {
		klog.Infof("Crusoe API authentication: the service account token works (%s %s)",
			req.Method, req.URL.Path)
		l.mode = "token"
	}
}

func (l *authLogger) fallback(req *http.Request, reason string, err error) {
	if reason == crusoe.ReasonTokenRetryPaused {
		// The failure that started the pause is already logged.
		klog.V(authDebugLogLevel).Infof("Crusoe API authentication: HMAC keys for %s %s, in the pause after a token failure",
			req.Method, req.URL.Path)

		return
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	switch reason {
	case crusoe.ReasonUnauthorized, crusoe.ReasonForbidden:
		// The auth server gave a token, but the API refused it for this route: most likely the
		// service account is missing a role. Log each one, since each names the route.
		klog.Warningf("Crusoe API authentication: the API answered %s to the service account token for %s %s; "+
			"the HMAC keys gave the answer", reason, req.Method, req.URL.Path)
	default:
		// No token. Log once per outage, not once per request.
		if l.mode != reason {
			klog.Warningf("Crusoe API authentication: no service account token (%s), using the HMAC keys "+
				"and asking again after %s: %v", reason, crusoe.TokenRetryPause, err)
		}
	}

	l.mode = reason
}
