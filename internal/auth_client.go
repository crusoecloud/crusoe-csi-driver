package internal

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/spf13/viper"
	"k8s.io/klog/v2"

	"github.com/crusoecloud/crusoe-csi-driver/internal/crusoe"
)

// Errors for credentials that cannot authenticate any request. The driver exits at startup with
// one of them rather than fail each Crusoe API request later.
var (
	errNoCredentials = errors.New("no Crusoe API credentials: set " +
		"CRUSOE_CLIENT_ID and CRUSOE_CLIENT_SECRET (IAM service account), " +
		"or CRUSOE_ACCESS_KEY and CRUSOE_SECRET_KEY (HMAC keys)")
	errServiceAccountRefusedNoHMAC = errors.New("service account settings refused and no HMAC keys to fall back to")
)

// newCrusoeAPIHTTPClientFromViper returns the HTTP client for every Crusoe API request of this
// process, from the flags and the environment.
func newCrusoeAPIHTTPClientFromViper() (*http.Client, error) {
	return newCrusoeAPIHTTPClient(
		serviceAccountCredentialsFromViper(),
		strings.TrimSpace(viper.GetString(CrusoeAccessKeyFlag)),
		strings.TrimSpace(viper.GetString(CrusoeSecretKeyFlag)),
	)
}

func serviceAccountCredentialsFromViper() crusoe.ServiceAccountCredentials {
	// A Secret value can end with a newline. Remove it, or the auth server refuses the value.
	return crusoe.ServiceAccountCredentials{
		ClientID:     strings.TrimSpace(viper.GetString(CrusoeClientIDFlag)),
		ClientSecret: strings.TrimSpace(viper.GetString(CrusoeClientSecretFlag)),
		TokenURL:     strings.TrimSpace(viper.GetString(CrusoeTokenURLFlag)),
		Audience:     strings.TrimSpace(viper.GetString(CrusoeAudienceFlag)),
	}
}

// newCrusoeAPIHTTPClient returns the HTTP client for the Crusoe API:
//
//   - No client ID: the HMAC keys only, as before service account support.
//   - A client ID: the service account token first, and the HMAC keys as a fallback when the
//     Secret holds them. Without HMAC keys a token failure is returned to the caller.
//   - Service account settings that the client refuses (a client ID without a client secret, or
//     only one of token URL and audience): logged as an error, and the HMAC keys only. A broken
//     Secret must not stop volume operations that the HMAC keys can do.
//
// It returns an error when no request could be authenticated: neither usable service account
// settings nor both HMAC keys.
func newCrusoeAPIHTTPClient(creds crusoe.ServiceAccountCredentials, accessKey, secretKey string,
) (*http.Client, error) {
	hasHMAC := accessKey != "" && secretKey != ""

	if creds.ClientID == "" {
		if !hasHMAC {
			return nil, errNoCredentials
		}

		klog.Infof("Crusoe API authentication: HMAC keys only (%s is not set)", envName(CrusoeClientIDFlag))

		return crusoe.NewHMACHTTPClient(accessKey, secretKey), nil
	}

	logger := &authLogger{}

	client, err := crusoe.NewServiceAccountHTTPClient(creds, accessKey, secretKey, crusoe.AuthHooks{
		Success:    logger.success,
		Fallback:   logger.fallback,
		TokenError: logger.tokenError,
	})
	if err != nil {
		if !hasHMAC {
			return nil, fmt.Errorf("%w: %w", errServiceAccountRefusedNoHMAC, err)
		}

		klog.Errorf("Crusoe API authentication: service account settings refused, using HMAC keys only: %v", err)

		return crusoe.NewHMACHTTPClient(accessKey, secretKey), nil
	}

	tokenURL := creds.TokenURL
	if tokenURL == "" {
		tokenURL = "the production default"
	}

	fallback := "HMAC keys as fallback"
	if !hasHMAC {
		fallback = "no fallback (no HMAC keys)"
	}

	klog.Infof("Crusoe API authentication: service account %s first, %s (token URL: %s)",
		creds.ClientID, fallback, tokenURL)

	return client, nil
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

// tokenError logs a request that failed with no token and no fallback: the auth server gave no
// usable answer, or there are no HMAC keys. Once per outage, like the fallback lines.
func (l *authLogger) tokenError(req *http.Request, reason string, err error) {
	if reason == crusoe.ReasonTokenRetryPaused {
		klog.V(authDebugLogLevel).Infof("Crusoe API authentication: %s %s failed, in the pause after a token failure",
			req.Method, req.URL.Path)

		return
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if l.mode != reason {
		klog.Warningf("Crusoe API authentication: no service account token (%s), requests fail until the auth "+
			"server answers; asking again after %s: %v", reason, crusoe.TokenRetryPause, err)
	}

	l.mode = reason
}
