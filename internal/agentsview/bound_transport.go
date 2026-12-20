package agentsview

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"go.kenn.io/kata/internal/config"
)

type attributionPermanentError struct{ err error }

// ErrBoundIdentityMismatch indicates the identity changed before model dispatch.
var ErrBoundIdentityMismatch = errors.New("attribution identity mismatch")

func (e *attributionPermanentError) Error() string { return e.err.Error() }
func (e *attributionPermanentError) Unwrap() error { return e.err }
func permanentAttribution(err error) error         { return &attributionPermanentError{err: err} }

// IsPermanentAttributionError identifies failures requiring reload or restart.
func IsPermanentAttributionError(err error) bool {
	var permanent *attributionPermanentError
	return errors.As(err, &permanent)
}

type attributionHTTPError struct{ status int }

func (e *attributionHTTPError) Error() string { return fmt.Sprintf("attribution HTTP %d", e.status) }

// BoundInvocation performs all requests on a single connection. A closed
// connection can never be replaced, even by net/http's retry machinery.
func BoundInvocation(ctx context.Context, cfg config.ResolvedAgentsView, trustPrivate bool, expected AttributionIdentity, request InvocationModelRequest, beforePost ...func(context.Context) error) (InvocationModelResponse, error) {
	if err := expected.Validate(); err != nil {
		return InvocationModelResponse{}, err
	}
	request.ArchiveID, request.Principal = expected.ArchiveID, expected.Principal
	if err := request.Validate(); err != nil {
		return InvocationModelResponse{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	get, closeTransport, err := newAttributionConnection(ctx, cfg, trustPrivate)
	if err != nil {
		return InvocationModelResponse{}, err
	}
	defer closeTransport()
	data, err := get(http.MethodGet, "/api/v1/version", nil)
	if err != nil {
		return InvocationModelResponse{}, err
	}
	var version struct {
		APIVersion int `json:"api_version"`
	}
	if json.Unmarshal(data, &version) != nil || version.APIVersion < AttributionAPIVersion {
		return InvocationModelResponse{}, permanentAttribution(errors.New("unsupported attribution API version"))
	}
	data, err = get(http.MethodGet, "/api/v1/invocations/identity", nil)
	if err != nil {
		return InvocationModelResponse{}, err
	}
	identity, err := ParseAttributionIdentity(data)
	if err != nil {
		return InvocationModelResponse{}, permanentAttribution(err)
	}
	if identity != expected {
		return InvocationModelResponse{}, ErrBoundIdentityMismatch
	}
	body, err := json.Marshal(request)
	if err != nil {
		return InvocationModelResponse{}, err
	}
	if len(beforePost) > 0 && beforePost[0] != nil {
		if err := beforePost[0](ctx); err != nil {
			return InvocationModelResponse{}, err
		}
	}
	data, err = get(http.MethodPost, "/api/v1/invocations/model", body)
	if err != nil {
		return InvocationModelResponse{}, err
	}
	result, err := ParseInvocationModelResponse(data, request.Agent)
	if err != nil {
		return result, permanentAttribution(err)
	}
	return result, nil
}

// newAttributionConnection pins all requests to a single non-replaceable connection.
func newAttributionConnection(ctx context.Context, cfg config.ResolvedAgentsView, trustPrivate bool) (func(string, string, []byte) ([]byte, error), func(), error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.ForceAttemptHTTP2 = false
	transport.TLSNextProto = make(map[string]func(string, *tls.Conn) http.RoundTripper)
	var used atomic.Bool
	dialer := &net.Dialer{}
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if !used.CompareAndSwap(false, true) {
			return nil, errors.New("attribution connection cannot be replaced")
		}
		return dialer.DialContext(ctx, network, addr)
	}
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if err := (config.BearerPolicy{TrustPrivateNetwork: trustPrivate}).ConfigureClient(client, cfg.URL, cfg.Token); err != nil {
		return nil, nil, err
	}
	base := strings.TrimRight(cfg.URL, "/")
	get := func(method, path string, body []byte) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, method, base+path, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		if method == http.MethodPost {
			req.Header.Set("Content-Type", "application/json")
			req.GetBody = nil
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, errors.New("attribution request failed")
		}
		defer func() { _ = resp.Body.Close() }()
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxAttributionResponseBytes+1))
		if resp.StatusCode != http.StatusOK {
			statusErr := &attributionHTTPError{status: resp.StatusCode}
			if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
				return nil, permanentAttribution(statusErr)
			}
			return nil, statusErr
		}
		if err != nil {
			return nil, err
		}
		if len(data) > maxAttributionResponseBytes {
			return nil, permanentAttribution(errors.New("attribution response too large"))
		}
		if resp.Close && method != http.MethodPost {
			return nil, errors.New("attribution connection closed")
		}
		return data, nil
	}
	return get, transport.CloseIdleConnections, nil
}
