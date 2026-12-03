package crusoe

import (
	"context"
	"errors"
	"net/http"
	"sync"

	clientauth "github.com/crusoecloud/client-go/auth"
	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/oauth2"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

// Credentials carries both credential types an installation may hold during the
// IAM service account migration: the OAuth2 client credentials of the cluster's
// service account, and the legacy per-user HMAC key pair.
type Credentials struct {
	// AccessKey and SecretKey are the legacy HMAC API key pair.
	AccessKey string
	SecretKey string
	// ClientID and ClientSecret identify the cluster's IAM service account.
	ClientID     string
	ClientSecret string
	// TokenURL is the OAuth2 token endpoint the client credentials are exchanged
	// at. Empty selects client-go's production default; non-production clusters
	// must set it together with Audience, because neither can be derived from the
	// API endpoint.
	TokenURL string
	// Audience is sent as the token request's audience parameter. Empty selects
	// client-go's production default.
	Audience string
	// ClusterID labels the auth metrics so a noisy fallback can be traced to the
	// cluster it comes from. Each controller serves one cluster, so this is a
	// single constant value per process.
	ClusterID string
}

// HasServiceAccount reports whether a service account credential is configured.
func (c Credentials) HasServiceAccount() bool {
	return c.ClientID != "" && c.ClientSecret != ""
}

// HasHMAC reports whether the legacy HMAC key pair is configured.
func (c Credentials) HasHMAC() bool {
	return c.AccessKey != "" && c.SecretKey != ""
}

// clusterIDLabel carries Credentials.ClusterID on every auth metric, so a noisy
// series can be traced to the cluster it comes from.
const clusterIDLabel = "cluster_id"

// saAuthSuccessTotal counts requests the service account token authenticated
// successfully, labelled by cluster. It is the denominator the fallback counter
// needs: fallback_total staying at zero only means "safe to remove HMAC" when
// success_total is non-zero — otherwise zero fallbacks can just mean the service
// account was never exercised.
//
//nolint:gochecknoglobals // prometheus collectors are registered once, process-wide
var saAuthSuccessTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "crusoe_lb_controller_sa_auth_success_total",
	Help: "Crusoe API requests authenticated with the service account token (JWT).",
}, []string{clusterIDLabel})

// saFallbackTotal counts requests that were retried with the HMAC keys after the
// service account token was rejected. Per the IAM SA RFC, this metric going
// silent fleet-wide (with success_total non-zero) is the signal that the HMAC
// keys can be removed. The reason label distinguishes an API rejection
// (unauthorized/forbidden) from a token exchange the auth server refused.
//
//nolint:gochecknoglobals // prometheus collectors are registered once, process-wide
var saFallbackTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "crusoe_lb_controller_sa_auth_fallback_total",
	Help: "Requests that fell back to HMAC key auth after service account auth was rejected.",
}, []string{clusterIDLabel, "reason"})

// saTokenRefreshTotal counts cached service account tokens dropped because the
// API answered 401 to them. The oauth2 layer otherwise serves a cached token
// until expires_in runs out, so without the drop a mid-lifetime revocation
// (service account disabled, secret rotated, signing key rotated away) poisons
// every request for up to the token's remaining lifetime. A non-zero rate here
// outside planned credential rotations is worth investigating.
//
//nolint:gochecknoglobals // prometheus collectors are registered once, process-wide
var saTokenRefreshTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "crusoe_lb_controller_sa_token_refresh_total",
	Help: "Cached service account tokens dropped and refetched after the API rejected one as unauthenticated (401).",
}, []string{clusterIDLabel})

//nolint:gochecknoinits // controller-runtime's documented pattern for registering custom metrics
func init() {
	metrics.Registry.MustRegister(saAuthSuccessTotal, saFallbackTotal, saTokenRefreshTotal)
}

// NewAPIHTTPClient returns the http.Client every Crusoe API call goes through,
// choosing the authentication the configured credentials allow:
//
//   - service account only: JWT bearer auth, refreshed automatically before
//     expiry; a 401 from the API drops the cached token and retries once with
//     a freshly fetched one (see renewingTransport)
//   - HMAC keys only: request signing, as before service accounts existed
//   - both: JWT first, with the same 401 refresh-and-retry; a request still
//     rejected as unauthenticated (401/403) after that is replayed with the
//     HMAC signature, counting saFallbackTotal
//
// ctx is captured by the token source for its background refreshes, so pass a
// process-lifetime context, not a request-scoped one.
func NewAPIHTTPClient(ctx context.Context, creds Credentials) (*http.Client, error) {
	if !creds.HasServiceAccount() {
		return NewHTTPClient(creds.AccessKey, creds.SecretKey), nil
	}

	// rebuild returns a fresh service account transport, with an empty token
	// cache. Re-running the constructor is the one supported way to drop the
	// token client-go's oauth2 layer caches: the token source itself is buried
	// inside the returned client and exposes no invalidation.
	rebuild := func() (http.RoundTripper, error) {
		saCfg, err := clientauth.NewServiceAccountConfig(ctx, creds.ClientID, creds.ClientSecret, creds.TokenURL, creds.Audience)
		if err != nil {
			return nil, err //nolint:wrapcheck // the config error already names what was rejected
		}

		return saCfg.HTTPClient.Transport, nil
	}

	initial, err := rebuild()
	if err != nil {
		return nil, err
	}

	saTransport := saLoggingTransport{
		inner: &renewingTransport{
			current:   initial,
			rebuild:   rebuild,
			clusterID: creds.ClusterID,
		},
		clientID:  creds.ClientID,
		clusterID: creds.ClusterID,
	}

	if !creds.HasHMAC() {
		return &http.Client{Transport: saTransport}, nil
	}

	return &http.Client{Transport: &fallbackTransport{
		primary:   saTransport,
		fallback:  NewAuthenticatingTransport(nil, creds.AccessKey, creds.SecretKey),
		clusterID: creds.ClusterID,
	}}, nil
}

// saLoggingTransport logs each Crusoe API request the service account path
// authenticates, so SA usage is visible directly rather than inferred from the
// absence of a fallback line. It logs only on a response the API accepted (not
// 401/403, and not a token-fetch error), so a request that then falls back to
// HMAC is never mislabeled as service-account authenticated.
type saLoggingTransport struct {
	inner     http.RoundTripper
	clientID  string
	clusterID string
}

func (t saLoggingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.inner.RoundTrip(req)
	if err == nil && resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
		saAuthSuccessTotal.WithLabelValues(t.clusterID).Inc()
		log.Log.WithName("crusoe-auth").Info(
			"Crusoe API request authenticated with service account token (JWT)",
			"method", req.Method, "path", req.URL.Path, "status", resp.StatusCode,
			"clientID", t.clientID, "clusterID", t.clusterID,
		)
	}

	//nolint:wrapcheck // transport errors are forwarded untouched, like every RoundTripper
	return resp, err
}

// renewingTransport sends requests through the service account transport and,
// when the API answers 401, swaps that transport for a freshly built one —
// dropping the token the oauth2 layer caches until expiry — and retries the
// request once with the new token.
//
// Without the swap, a token the API stops accepting mid-lifetime (the service
// account revoked, its secret rotated with outstanding tokens invalidated, the
// auth server's signing key rotated away) poisons every request until
// expires_in runs out: an SA-only installation loses every load balancer
// operation for up to the token's remaining lifetime, and a dual-credential one
// pays a doubled round trip per request.
//
// Only a 401 drops the token. A 403 means the API accepted who the token says
// we are and refused the role, so a fresh token would change nothing; caching
// through it is correct. A token-exchange error never reaches here — the oauth2
// layer caches only successful exchanges, so there is nothing to drop.
type renewingTransport struct {
	// rebuild returns a fresh service account transport with an empty token
	// cache. It re-runs configuration already validated at construction time,
	// so a failure means the world changed underneath; the old transport then
	// stays in place and the next 401 tries again.
	rebuild   func() (http.RoundTripper, error)
	clusterID string

	mu      sync.Mutex
	current http.RoundTripper
}

func (t *renewingTransport) transport() http.RoundTripper {
	t.mu.Lock()
	defer t.mu.Unlock()

	return t.current
}

// renew swaps in a fresh transport unless another request already did: used is
// compared against current so N concurrent 401s cause one rebuild, not N. The
// boolean reports whether the returned transport differs from used, i.e.
// whether a retry could see a different outcome.
func (t *renewingTransport) renew(used http.RoundTripper) (http.RoundTripper, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.current != used {
		return t.current, true
	}

	fresh, err := t.rebuild()
	if err != nil {
		log.Log.WithName("crusoe-auth").Error(err,
			"failed to rebuild the service account transport, keeping the rejected token",
			"clusterID", t.clusterID)

		return t.current, false
	}
	t.current = fresh

	return fresh, true
}

func (t *renewingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// Clone before the first attempt: a consumed body can only be replayed
	// through GetBody.
	retry, retryable := cloneForRetry(req)

	used := t.transport()
	resp, err := used.RoundTrip(req)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		//nolint:wrapcheck // transport errors are forwarded untouched, like every RoundTripper
		return resp, err
	}

	// 401: the API did not accept the token at all. Drop the cache so the next
	// exchange fetches a fresh token, and retry this request once with it.
	saTokenRefreshTotal.WithLabelValues(t.clusterID).Inc()
	log.Log.WithName("crusoe-auth").Info(
		"Crusoe API rejected the service account token (401), dropping the cached token",
		"method", req.Method, "path", req.URL.Path, "clusterID", t.clusterID,
	)

	fresh, renewed := t.renew(used)
	if !renewed || !retryable {
		// Nothing new to try, or a streaming body that cannot be re-read;
		// surface the rejection as-is. The dropped cache still helps the next
		// request.
		return resp, nil
	}

	_ = resp.Body.Close()

	//nolint:wrapcheck // transport errors are forwarded untouched, like every RoundTripper
	return fresh.RoundTrip(retry)
}

// fallbackTransport sends every request with the service account token and
// replays one the API rejects as unauthenticated with the HMAC signature.
//
// Only an authentication rejection triggers the replay: a 401/403 response, or a
// token exchange the auth server itself refused. A network error or an auth
// server outage does not, because falling back on those would silently move the
// fleet off service accounts whenever Hydra has a bad day.
type fallbackTransport struct {
	primary   http.RoundTripper
	fallback  http.RoundTripper
	clusterID string
}

func (t *fallbackTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// Clone before the first attempt: the fallback transport signs by mutating its
	// request, and a consumed body can only be replayed through GetBody.
	retry, retryable := cloneForRetry(req)

	resp, err := t.primary.RoundTrip(req)

	// reason classifies why the service account token was rejected, for the metric
	// label and the log. An empty reason means the request succeeded and no
	// fallback is needed.
	var reason string
	switch {
	case err != nil:
		if !isTokenAuthError(err) {
			return nil, err
		}
		reason = "token_rejected"
	case resp.StatusCode == http.StatusUnauthorized:
		reason = "unauthorized"
	case resp.StatusCode == http.StatusForbidden:
		reason = "forbidden"
	default:
		return resp, nil
	}

	if !retryable {
		// A streaming body that cannot be re-read; surface the rejection as-is.
		return resp, err
	}

	if resp != nil {
		_ = resp.Body.Close()
	}

	saFallbackTotal.WithLabelValues(t.clusterID, reason).Inc()
	log.Log.WithName("crusoe-auth").Info(
		"service account auth rejected, falling back to HMAC keys",
		"method", req.Method, "path", req.URL.Path, "reason", reason,
		"clusterID", t.clusterID, "error", errString(err),
	)

	//nolint:wrapcheck // transport errors are forwarded untouched, like every RoundTripper
	return t.fallback.RoundTrip(retry)
}

// cloneForRetry returns a copy of req that can be sent after req itself has
// been. It reports false when the body cannot be reproduced.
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

// isTokenAuthError reports whether err is the auth server refusing the client
// credentials during the token exchange, as opposed to the exchange failing for
// reasons retrying with the same credentials could fix (network, server error).
func isTokenAuthError(err error) bool {
	var retrieveErr *oauth2.RetrieveError
	if !errors.As(err, &retrieveErr) || retrieveErr.Response == nil {
		return false
	}

	switch retrieveErr.Response.StatusCode {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden:
		// 400 carries OAuth2's invalid_client/invalid_grant style rejections.
		return true
	default:
		return false
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}

	return err.Error()
}
