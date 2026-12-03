package crusoe

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/oauth2"
)

// recordingTransport answers every request with a canned response or error and
// remembers the last request it saw, including its body.
type recordingTransport struct {
	status   int
	err      error
	requests int
	lastBody string
}

func (rt *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.requests++
	if req.Body != nil {
		body, _ := io.ReadAll(req.Body)
		rt.lastBody = string(body)
	}

	if rt.err != nil {
		return nil, rt.err
	}

	return &http.Response{StatusCode: rt.status, Body: http.NoBody}, nil
}

func newTestRequest(t *testing.T, body string) *http.Request {
	t.Helper()

	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://api.example/v1alpha5/things", reader)
	if err != nil {
		t.Fatalf("building request: %v", err)
	}

	return req
}

func TestFallbackTransportPassesThroughSuccess(t *testing.T) {
	primary := &recordingTransport{status: http.StatusOK}
	fallback := &recordingTransport{status: http.StatusOK}
	transport := &fallbackTransport{primary: primary, fallback: fallback}

	resp, err := transport.RoundTrip(newTestRequest(t, ""))
	if err != nil {
		t.Fatalf("round trip failed: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected 200, got %d", resp.StatusCode)
	}
	if fallback.requests != 0 {
		t.Errorf("fallback must not run on success, ran %d times", fallback.requests)
	}
}

func TestFallbackTransportRetriesOnUnauthorized(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		primary := &recordingTransport{status: status}
		fallback := &recordingTransport{status: http.StatusOK}
		transport := &fallbackTransport{primary: primary, fallback: fallback}

		resp, err := transport.RoundTrip(newTestRequest(t, `{"name":"lb"}`))
		if err != nil {
			t.Fatalf("status %d: round trip failed: %v", status, err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Errorf("status %d: expected the fallback's 200, got %d", status, resp.StatusCode)
		}
		if fallback.requests != 1 {
			t.Errorf("status %d: expected one fallback request, got %d", status, fallback.requests)
		}
		if fallback.lastBody != `{"name":"lb"}` {
			t.Errorf("status %d: fallback got body %q, want the original body", status, fallback.lastBody)
		}
	}
}

func TestFallbackTransportRetriesOnTokenRejection(t *testing.T) {
	tokenRejected := &oauth2.RetrieveError{Response: &http.Response{StatusCode: http.StatusUnauthorized}}
	primary := &recordingTransport{err: tokenRejected}
	fallback := &recordingTransport{status: http.StatusOK}
	transport := &fallbackTransport{primary: primary, fallback: fallback}

	resp, err := transport.RoundTrip(newTestRequest(t, ""))
	if err != nil {
		t.Fatalf("round trip failed: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected the fallback's 200, got %d", resp.StatusCode)
	}
	if fallback.requests != 1 {
		t.Errorf("expected one fallback request, got %d", fallback.requests)
	}
}

func TestFallbackTransportDoesNotRetryOnOutage(t *testing.T) {
	cases := map[string]error{
		"network error":     errors.New("connection refused"),
		"token server down": &oauth2.RetrieveError{Response: &http.Response{StatusCode: http.StatusServiceUnavailable}},
	}

	for name, primaryErr := range cases {
		primary := &recordingTransport{err: primaryErr}
		fallback := &recordingTransport{status: http.StatusOK}
		transport := &fallbackTransport{primary: primary, fallback: fallback}

		_, err := transport.RoundTrip(newTestRequest(t, ""))
		if err == nil {
			t.Errorf("%s: expected the primary's error to surface", name)
		}
		if fallback.requests != 0 {
			t.Errorf("%s: fallback must not run, ran %d times", name, fallback.requests)
		}
	}
}

func TestFallbackTransportDoesNotRetryServerErrors(t *testing.T) {
	primary := &recordingTransport{status: http.StatusInternalServerError}
	fallback := &recordingTransport{status: http.StatusOK}
	transport := &fallbackTransport{primary: primary, fallback: fallback}

	resp, err := transport.RoundTrip(newTestRequest(t, ""))
	if err != nil {
		t.Fatalf("round trip failed: %v", err)
	}
	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("expected the primary's 500 to surface, got %d", resp.StatusCode)
	}
	if fallback.requests != 0 {
		t.Errorf("fallback must not run on a server error, ran %d times", fallback.requests)
	}
}

func TestNewAPIHTTPClientSelectsByCredentials(t *testing.T) {
	hmacOnly, err := NewAPIHTTPClient(context.Background(), Credentials{AccessKey: "ak", SecretKey: "sk"})
	if err != nil {
		t.Fatalf("HMAC-only client: %v", err)
	}
	if _, ok := hmacOnly.Transport.(AuthenticatingTransport); !ok {
		t.Errorf("HMAC-only credentials should produce the signing transport, got %T", hmacOnly.Transport)
	}

	saOnly, err := NewAPIHTTPClient(context.Background(), Credentials{ClientID: "id", ClientSecret: "secret"})
	if err != nil {
		t.Fatalf("SA-only client: %v", err)
	}
	if _, ok := saOnly.Transport.(*fallbackTransport); ok {
		t.Error("SA-only credentials must not produce a fallback transport")
	}

	both, err := NewAPIHTTPClient(context.Background(), Credentials{
		AccessKey: "ak", SecretKey: "sk", ClientID: "id", ClientSecret: "secret",
	})
	if err != nil {
		t.Fatalf("dual-credential client: %v", err)
	}
	if _, ok := both.Transport.(*fallbackTransport); !ok {
		t.Errorf("both credential types should produce the fallback transport, got %T", both.Transport)
	}
}

func TestNewAPIHTTPClientRejectsInsecureTokenURL(t *testing.T) {
	_, err := NewAPIHTTPClient(context.Background(), Credentials{
		ClientID: "id", ClientSecret: "secret", TokenURL: "http://auth.example/oauth2/token",
	})
	if err == nil {
		t.Fatal("expected a plain-http token URL to be rejected")
	}
}

func TestRenewingTransportRefreshesOn401(t *testing.T) {
	stale := &recordingTransport{status: http.StatusUnauthorized}
	fresh := &recordingTransport{status: http.StatusOK}
	rebuilds := 0
	transport := &renewingTransport{
		current: stale,
		rebuild: func() (http.RoundTripper, error) {
			rebuilds++
			return fresh, nil
		},
	}

	resp, err := transport.RoundTrip(newTestRequest(t, `{"name":"lb"}`))
	if err != nil {
		t.Fatalf("round trip failed: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected the retry's 200, got %d", resp.StatusCode)
	}
	if rebuilds != 1 {
		t.Errorf("expected one rebuild, got %d", rebuilds)
	}
	if fresh.requests != 1 {
		t.Errorf("expected one request through the fresh transport, got %d", fresh.requests)
	}
	if fresh.lastBody != `{"name":"lb"}` {
		t.Errorf("retry got body %q, want the original body", fresh.lastBody)
	}
	if transport.transport() != fresh {
		t.Error("the fresh transport should have replaced the rejected one")
	}
}

func TestRenewingTransportKeepsTokenOn403(t *testing.T) {
	primary := &recordingTransport{status: http.StatusForbidden}
	transport := &renewingTransport{
		current: primary,
		rebuild: func() (http.RoundTripper, error) {
			t.Fatal("a 403 must not drop the token: the API accepted the token and refused the role")
			return nil, nil
		},
	}

	resp, err := transport.RoundTrip(newTestRequest(t, ""))
	if err != nil {
		t.Fatalf("round trip failed: %v", err)
	}
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("expected the 403 to surface untouched, got %d", resp.StatusCode)
	}
	if primary.requests != 1 {
		t.Errorf("expected exactly one attempt, got %d", primary.requests)
	}
}

func TestRenewingTransportSurvivesRebuildFailure(t *testing.T) {
	stale := &recordingTransport{status: http.StatusUnauthorized}
	transport := &renewingTransport{
		current: stale,
		rebuild: func() (http.RoundTripper, error) {
			return nil, errors.New("auth server unreachable")
		},
	}

	resp, err := transport.RoundTrip(newTestRequest(t, ""))
	if err != nil {
		t.Fatalf("round trip failed: %v", err)
	}
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("expected the original 401 to surface, got %d", resp.StatusCode)
	}
	if stale.requests != 1 {
		t.Errorf("a failed rebuild must not retry with the same token, got %d attempts", stale.requests)
	}
	if transport.transport() != stale {
		t.Error("the old transport should stay in place when rebuilding fails")
	}
}

// saTestServers starts a fake OAuth2 token endpoint that mints "tok-1",
// "tok-2", ... per exchange, and returns it with a context that lets the
// oauth2 layer trust its TLS certificate. The API handler decides what each
// bearer token gets back.
func saTestServers(t *testing.T, api http.HandlerFunc) (authURL string, tokenCalls *int32, ctx context.Context, apiURL string) {
	t.Helper()

	var calls int32
	auth := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"access_token":"tok-%d","token_type":"bearer","expires_in":3600}`, n)
	}))
	t.Cleanup(auth.Close)

	apiServer := httptest.NewServer(api)
	t.Cleanup(apiServer.Close)

	// The token fetch honours a context-supplied client (client-go only injects
	// its default when none is set), which is how the test certificate gets
	// trusted. API calls do not use it.
	ctx = context.WithValue(context.Background(), oauth2.HTTPClient, auth.Client())

	return auth.URL + "/oauth2/token", &calls, ctx, apiServer.URL
}

// TestSAOnlyClientRefreshesRejectedToken is the revocation scenario: the API
// stops accepting the first token mid-lifetime. The client must fetch a second
// token and succeed, not serve 401s from the cache until expiry.
func TestSAOnlyClientRefreshesRejectedToken(t *testing.T) {
	var apiCalls int32
	tokenURL, tokenCalls, ctx, apiURL := saTestServers(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&apiCalls, 1)
		if r.Header.Get("Authorization") == "Bearer tok-1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	})

	client, err := NewAPIHTTPClient(ctx, Credentials{
		ClientID: "id", ClientSecret: "secret", TokenURL: tokenURL, Audience: "test",
	})
	if err != nil {
		t.Fatalf("building client: %v", err)
	}

	resp, err := client.Get(apiURL + "/v1alpha5/things") //nolint:noctx // test request
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected 200 after the token refresh, got %d", resp.StatusCode)
	}
	if got := atomic.LoadInt32(tokenCalls); got != 2 {
		t.Errorf("expected a second token exchange after the 401, got %d", got)
	}
	if got := atomic.LoadInt32(&apiCalls); got != 2 {
		t.Errorf("expected the request to be retried once, got %d API calls", got)
	}
}

// TestDualCredentialClientRetriesFreshTokenBeforeHMAC pins the ordering: a 401
// first drops the cached token and retries with a fresh one, and only a request
// the API still rejects falls back to the HMAC signature.
func TestDualCredentialClientRetriesFreshTokenBeforeHMAC(t *testing.T) {
	var sawAuth []string
	tokenURL, tokenCalls, ctx, apiURL := saTestServers(t, func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		sawAuth = append(sawAuth, auth)
		if strings.HasPrefix(auth, "Bearer tok-") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		// The HMAC signature ("Bearer 1.0:<key>:<sig>") is accepted.
		w.WriteHeader(http.StatusOK)
	})

	client, err := NewAPIHTTPClient(ctx, Credentials{
		AccessKey: "ak", SecretKey: "sk",
		ClientID: "id", ClientSecret: "secret", TokenURL: tokenURL, Audience: "test",
	})
	if err != nil {
		t.Fatalf("building client: %v", err)
	}

	resp, err := client.Get(apiURL + "/v1alpha5/things") //nolint:noctx // test request
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected the HMAC fallback's 200, got %d", resp.StatusCode)
	}
	if got := atomic.LoadInt32(tokenCalls); got != 2 {
		t.Errorf("expected the 401 to force a second token exchange, got %d", got)
	}
	if len(sawAuth) != 3 ||
		sawAuth[0] != "Bearer tok-1" || sawAuth[1] != "Bearer tok-2" ||
		!strings.HasPrefix(sawAuth[2], "Bearer 1.0:ak:") {
		t.Errorf("expected tok-1, tok-2, then the HMAC signature; saw %q", sawAuth)
	}
}
