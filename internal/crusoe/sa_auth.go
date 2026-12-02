package crusoe

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"golang.org/x/oauth2"

	"github.com/crusoecloud/client-go/auth"
)

// The service account client follows the design of the Crusoe Slurm operator
// (internal/platform/crusoeauth) and the load balancer controller: send each request with the
// service account token first, and send it again with the HMAC keys only when the token does
// not work.

// TokenTimeout is the limit for one token request to the auth server.
const TokenTimeout = 5 * time.Second

// TokenRetryPause is the time after a token failure in which the client does not ask the auth
// server again. In this time each request uses the HMAC keys immediately.
const TokenRetryPause = 30 * time.Second

// Reasons for a fallback to the HMAC keys.
const (
	ReasonTokenRejected           = "token_rejected"
	ReasonTokenServiceUnreachable = "token_service_unreachable"
	// ReasonTokenRetryPaused is for a request in the pause after a token failure. The client
	// sent no token request for it.
	ReasonTokenRetryPaused = "token_retry_paused" //nolint:gosec // a reason name, not a credential
	ReasonUnauthorized     = "unauthorized"
	ReasonForbidden        = "forbidden"
)

// Errors that NewServiceAccountHTTPClient returns for a configuration it refuses.
var (
	ErrNoClientSecret   = errors.New("client secret is empty")
	ErrPartialEndpoints = errors.New("token URL and audience must both be set or both be empty")
	ErrUnknownTransport = errors.New("client-go did not return an oauth2 transport")
	// ErrTokenRetryPaused is the error of a token step in the pause after a token failure.
	// It wraps that failure.
	ErrTokenRetryPaused = errors.New("no token request in the pause after a token failure")
)

// maxDrainBytes limits how much of a refused answer is read before the connection is reused.
const maxDrainBytes = 1 << 16

// ServiceAccountCredentials is the identity of a Crusoe IAM service account.
type ServiceAccountCredentials struct {
	ClientID     string
	ClientSecret string
	TokenURL     string
	Audience     string
}

// AuthHooks tell the caller what the client did. A nil hook is permitted.
type AuthHooks struct {
	// Success runs after a request that the REST API did not refuse (401 or 403) with the token.
	Success func(req *http.Request)
	// Fallback runs when the HMAC keys gave the answer. err is the token error, or nil.
	Fallback func(req *http.Request, reason string, err error)
}

// NewHMACHTTPClient returns a client that signs each request with the HMAC keys.
func NewHMACHTTPClient(accessKey, secretKey string) *http.Client {
	return &http.Client{Transport: NewAuthenticatingTransport(nil, accessKey, secretKey)}
}

// NewServiceAccountHTTPClient returns a client that sends each request with the service account
// token and uses the HMAC keys when the token does not work. With an empty access key or secret
// key there is no fallback: a token failure is returned to the caller, and a 401 or 403 answer to
// the token is the answer of the request.
func NewServiceAccountHTTPClient(creds ServiceAccountCredentials, accessKey, secretKey string, hooks AuthHooks,
) (*http.Client, error) {
	return newServiceAccountHTTPClient(creds, accessKey, secretKey, hooks,
		&http.Client{Timeout: TokenTimeout}, TokenRetryPause)
}

func newServiceAccountHTTPClient(creds ServiceAccountCredentials, accessKey, secretKey string, hooks AuthHooks,
	tokenHTTP *http.Client, retryPause time.Duration,
) (*http.Client, error) {
	if creds.ClientSecret == "" {
		return nil, ErrNoClientSecret
	}
	if (creds.TokenURL == "") != (creds.Audience == "") {
		return nil, ErrPartialEndpoints
	}

	// The token source keeps this context for each token request, so it must not end.
	// The client in the context sets the limit for one token request. It is a separate client,
	// so the token request never carries an HMAC signature.
	ctx := context.WithValue(context.Background(), oauth2.HTTPClient, tokenHTTP)

	saCfg, err := auth.NewClientSecretConfig(ctx, creds.ClientID, creds.ClientSecret, creds.TokenURL, creds.Audience)
	if err != nil {
		return nil, fmt.Errorf("service account config: %w", err)
	}
	oauthTransport, ok := saCfg.HTTPClient.Transport.(*oauth2.Transport)
	if !ok {
		return nil, ErrUnknownTransport
	}

	// A nil hmac means no fallback. Signing with an empty key would only add a second request
	// that the API refuses.
	var hmac http.RoundTripper
	if accessKey != "" && secretKey != "" {
		hmac = NewAuthenticatingTransport(nil, accessKey, secretKey)
	}

	return &http.Client{Transport: &serviceAccountTransport{
		source: &pausingTokenSource{source: oauthTransport.Source, pause: retryPause, now: time.Now},
		base:   http.DefaultTransport,
		hmac:   hmac,
		hooks:  hooks,
	}}, nil
}

// pausingTokenSource keeps a token failure for the time in pause. Without it, each request
// during an auth server outage waits for its own token request, one after the other.
type pausingTokenSource struct {
	source  oauth2.TokenSource
	now     func() time.Time
	err     error     // the last token failure, nil after a token
	retryAt time.Time // the first time at which the source asks the auth server again
	pause   time.Duration
	mu      sync.Mutex
}

// Token returns the token of the source. After a failure it returns ErrTokenRetryPaused, with
// no request to the auth server, until the pause ends.
func (s *pausingTokenSource) Token() (*oauth2.Token, error) {
	// One lock for the check and the token request. A request that waits for the lock then
	// sees the failure of the request before it and does not start its own token request.
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.err != nil && s.now().Before(s.retryAt) {
		return nil, fmt.Errorf("%w: %w", ErrTokenRetryPaused, s.err)
	}

	token, err := s.source.Token()
	if err != nil {
		s.err, s.retryAt = err, s.now().Add(s.pause)

		return nil, fmt.Errorf("service account token: %w", err)
	}
	s.err = nil

	return token, nil
}

type serviceAccountTransport struct {
	source oauth2.TokenSource
	base   http.RoundTripper
	hmac   http.RoundTripper // nil when there are no HMAC keys: no fallback
	hooks  AuthHooks
}

func (t *serviceAccountTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// Step 1: get the token. The request did not go to the REST API yet.
	token, err := t.source.Token()
	if err != nil {
		if t.hmac == nil {
			return nil, fmt.Errorf("no HMAC keys to fall back to: %w", err)
		}

		t.fallback(req, tokenFailureReason(err), err)

		//nolint:wrapcheck // the error of the HMAC request is the answer of this transport
		return t.hmac.RoundTrip(req.Clone(req.Context()))
	}

	// Make the HMAC copy before the first attempt uses the body.
	retry, canRetry := cloneForRetry(req)

	// Step 2: send with the token.
	withToken := req.Clone(req.Context())
	token.SetAuthHeader(withToken)

	resp, err := t.base.RoundTrip(withToken)
	if err != nil {
		//nolint:wrapcheck // the REST API gave no answer: no fallback, the caller sees the error
		return nil, err
	}

	reason, refused := tokenRefusalReason(resp.StatusCode)
	if !refused {
		if t.hooks.Success != nil {
			t.hooks.Success(req)
		}

		return resp, nil
	}

	if t.hmac == nil || !canRetry {
		return resp, nil
	}

	return t.retryWithHMAC(req, retry, resp, reason), nil
}

// tokenRefusalReason reports whether the API refused the token, and the fallback reason.
func tokenRefusalReason(status int) (string, bool) {
	switch status {
	case http.StatusUnauthorized:
		return ReasonUnauthorized, true
	case http.StatusForbidden:
		return ReasonForbidden, true
	default:
		return "", false
	}
}

// retryWithHMAC is step 3: send the request again with the HMAC keys. It returns the first answer
// when the HMAC request gets no answer.
func (t *serviceAccountTransport) retryWithHMAC(req, retry *http.Request, resp *http.Response, reason string,
) *http.Response {
	hmacResp, err := t.hmac.RoundTrip(retry)
	if err != nil {
		return resp // keep the answer that we have
	}

	// A failed drain only means that the connection is not reused.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes)) //nolint:errcheck // see above
	_ = resp.Body.Close()

	// Count only when the HMAC keys gave a different status. An equal status means that the
	// refusal is not about the token.
	if hmacResp.StatusCode != resp.StatusCode {
		t.fallback(req, reason, nil)
	}

	return hmacResp
}

func (t *serviceAccountTransport) fallback(req *http.Request, reason string, err error) {
	if t.hooks.Fallback != nil {
		t.hooks.Fallback(req, reason, err)
	}
}

// tokenFailureReason tells a refusal of the credentials from every other token failure.
func tokenFailureReason(err error) string {
	if errors.Is(err, ErrTokenRetryPaused) {
		return ReasonTokenRetryPaused
	}

	var retrieveErr *oauth2.RetrieveError
	if errors.As(err, &retrieveErr) && retrieveErr.Response != nil {
		switch retrieveErr.Response.StatusCode {
		case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden:
			return ReasonTokenRejected
		}
	}

	return ReasonTokenServiceUnreachable
}

// cloneForRetry returns a copy of req that can go out after req itself. It reports false
// when the body cannot be read a second time.
func cloneForRetry(req *http.Request) (*http.Request, bool) {
	clone := req.Clone(req.Context())
	if req.Body == nil || req.Body == http.NoBody {
		return clone, true
	}

	if req.GetBody == nil {
		return nil, false
	}

	body, err := req.GetBody()
	if err != nil {
		return nil, false
	}
	clone.Body = body

	return clone, true
}
