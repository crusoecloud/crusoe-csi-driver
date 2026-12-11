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
// not work. Fall back only when the credentials or the token are refused. An auth server
// outage (network error, timeout, 5xx) is returned to the caller: otherwise an outage would
// silently move every client back to the HMAC keys.

// TokenTimeout is the limit for one token request to the auth server.
const TokenTimeout = 5 * time.Second

// TokenRetryPause is the time after a token failure in which the client does not ask the auth
// server again. In this time each request fails at once, or uses the HMAC keys at once when
// the auth server refused the credentials.
const TokenRetryPause = 30 * time.Second

// Reasons for a fallback to the HMAC keys (AuthHooks.Fallback) or for a request that failed
// with no token (AuthHooks.TokenError).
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
	// TokenError runs when the request fails because there is no token and no fallback: the
	// auth server gave no usable answer (an outage is not a reason to use the HMAC keys), or
	// there are no HMAC keys.
	TokenError func(req *http.Request, reason string, err error)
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

	// newSource builds a token source with an empty token cache. The sources from client-go keep
	// the token until it expires and offer no way to drop it, so a new source is the only way to
	// get a new token before then (see pausingTokenSource.invalidate).
	newSource := func() (oauth2.TokenSource, error) {
		saCfg, err := auth.NewClientSecretConfig(ctx, creds.ClientID, creds.ClientSecret, creds.TokenURL, creds.Audience)
		if err != nil {
			return nil, fmt.Errorf("service account config: %w", err)
		}
		oauthTransport, ok := saCfg.HTTPClient.Transport.(*oauth2.Transport)
		if !ok {
			return nil, ErrUnknownTransport
		}

		return oauthTransport.Source, nil
	}

	source, err := newSource()
	if err != nil {
		return nil, err
	}

	// A nil hmac means no fallback. Signing with an empty key would only add a second request
	// that the API refuses.
	var hmac http.RoundTripper
	if accessKey != "" && secretKey != "" {
		hmac = NewAuthenticatingTransport(nil, accessKey, secretKey)
	}

	return &http.Client{Transport: &serviceAccountTransport{
		source: &pausingTokenSource{source: source, newSource: newSource, pause: retryPause, now: time.Now},
		base:   http.DefaultTransport,
		hmac:   hmac,
		hooks:  hooks,
	}}, nil
}

// pausingTokenSource keeps a token failure for the time in pause. Without it, each request
// during an auth server outage waits for its own token request, one after the other.
//
// It also drops the cached token when the REST API answers 401 to it (see invalidate).
type pausingTokenSource struct {
	source    oauth2.TokenSource
	newSource func() (oauth2.TokenSource, error) // a source with an empty cache; nil: no invalidate
	now       func() time.Time
	err       error     // the last token failure, nil after a token
	retryAt   time.Time // the first time at which the source asks the auth server again
	renewAt   time.Time // the first time at which invalidate builds a new source again
	pause     time.Duration
	mu        sync.Mutex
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

// invalidate drops the cached token, so that the next Token call asks the auth server for a new
// one. The REST API answers 401 to a token that it no longer accepts before the token expires:
// for example after a revocation or a key rotation. Without this, each request would use that
// token until it expires, and with no HMAC keys each request would fail.
//
// It builds a new source at most once per pause. The 401 answers to the requests that were
// already sent with the old token then do not drop the new token, and an API that refuses every
// token causes at most one token request per pause.
func (s *pausingTokenSource) invalidate() {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.newSource == nil || s.now().Before(s.renewAt) {
		return
	}

	source, err := s.newSource()
	if err != nil {
		// The same settings built a source at startup, so this does not happen. Keep the
		// old source: it still works until the token expires.
		return
	}
	s.source, s.renewAt = source, s.now().Add(s.pause)
}

// tokenInvalidator is a token source that can drop its cached token.
type tokenInvalidator interface {
	invalidate()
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
		reason := tokenFailureReason(err)

		if t.hmac == nil {
			t.tokenError(req, reason, err)

			return nil, fmt.Errorf("no HMAC keys to fall back to: %w", err)
		}

		if !isTokenRejected(err) {
			// The auth server gave no usable answer. Retrying with the same credentials can
			// fix that, so this is an outage to report, not a reason to use the HMAC keys.
			t.tokenError(req, reason, err)

			return nil, fmt.Errorf("no fallback to the HMAC keys for an auth server failure: %w", err)
		}

		t.fallback(req, reason, err)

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

	t.dropTokenAfter(resp.StatusCode)

	if t.hmac == nil || !canRetry {
		return resp, nil
	}

	return t.retryWithHMAC(req, retry, resp, reason), nil
}

// dropTokenAfter drops the cached token after a 401: the API does not accept the token at all,
// so the next request gets a new token. A 403 means that the token is good but lacks a role
// for this route, so the token stays.
func (t *serviceAccountTransport) dropTokenAfter(status int) {
	if status != http.StatusUnauthorized {
		return
	}
	if inv, ok := t.source.(tokenInvalidator); ok {
		inv.invalidate()
	}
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

func (t *serviceAccountTransport) tokenError(req *http.Request, reason string, err error) {
	if t.hooks.TokenError != nil {
		t.hooks.TokenError(req, reason, err)
	}
}

// tokenFailureReason tells a refusal of the credentials from every other token failure.
func tokenFailureReason(err error) string {
	if errors.Is(err, ErrTokenRetryPaused) {
		return ReasonTokenRetryPaused
	}

	if isTokenRejected(err) {
		return ReasonTokenRejected
	}

	return ReasonTokenServiceUnreachable
}

// isTokenRejected reports whether the auth server refused the client credentials (400, 401 or
// 403 to the token request), as opposed to the token request failing for a reason that a retry
// with the same credentials could fix (network error, timeout, 5xx). In the pause after a token
// failure it reports on the failure that started the pause, which ErrTokenRetryPaused wraps.
func isTokenRejected(err error) bool {
	var retrieveErr *oauth2.RetrieveError
	if !errors.As(err, &retrieveErr) || retrieveErr.Response == nil {
		return false
	}

	switch retrieveErr.Response.StatusCode {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden:
		return true
	default:
		return false
	}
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
