package client

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/pkg/client/generated"
)

func runCoordinatedCreate(ctx context.Context, c *generated.Client, root, withResponse bool, editors ...runtime.RequestEditorFn) error {
	issue := generated.KeyedIssue{Key: "inventory-r4", Title: "Prepare inventory"}
	if root {
		opts := &generated.CreateFederatedIssueRequestOptions{
			PathParams: &generated.CreateFederatedIssuePath{ProjectID: 7},
			Body: &generated.CreateFederatedIssueBody{
				Expected: generated.KeyedCreateAuthority{
					Version: 1, ProjectID: 7, EnrollmentID: 1, Horizon: 1,
					Actor: "tester", ProjectUID: "01HZNQ7VFPK1XGD8R5MABCD4P1",
					RootUID: "01HZNQ7VFPK1XGD8R5MABCD4P2", SpokeUID: "01HZNQ7VFPK1XGD8R5MABCD4P3",
				},
				Issue: issue,
			},
			Header: &generated.CreateFederatedIssueHeaders{},
		}
		if withResponse {
			_, err := c.CreateFederatedIssueWithResponse(ctx, opts, editors...)
			return err
		}
		_, err := c.CreateFederatedIssue(ctx, opts, editors...)
		return err
	}
	opts := &generated.CreateIssueViaHubRequestOptions{
		PathParams: &generated.CreateIssueViaHubPath{ProjectID: 7},
		Body:       &generated.CreateIssueViaHubBody{Actor: new("tester"), Issue: issue},
	}
	if withResponse {
		_, err := c.CreateIssueViaHubWithResponse(ctx, opts, editors...)
		return err
	}
	_, err := c.CreateIssueViaHub(ctx, opts, editors...)
	return err
}

func TestCoordinatedCreateRedirects(t *testing.T) {
	const base = "https://daemon.example"
	for _, kind := range []string{"official", "bounded", "scoped", "generated"} {
		for _, root := range []bool{false, true} {
			for _, withResponse := range []bool{false, true} {
				for _, status := range []int{301, 302, 303, 307, 308} {
					if kind == "generated" && status < 307 {
						continue
					}
					name := fmt.Sprintf("%s/root=%t/response=%t/%d", kind, root, withResponse, status)
					t.Run(name, func(t *testing.T) {
						operation := "/issues:via-hub"
						if root {
							operation = "/federation/issues:create-keyed"
						}
						var requests []string
						var rewindable bool
						var firstBody string
						transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
							requests = append(requests, r.Method+" "+r.URL.Path)
							if r.Body != nil {
								defer func() { _ = r.Body.Close() }()
							}
							response := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody, Request: r}
							if len(requests) == 1 {
								rewindable = r.GetBody != nil
								if r.Body == nil {
									return nil, fmt.Errorf("missing coordinated body")
								}
								body, err := io.ReadAll(r.Body)
								if err != nil {
									return nil, err
								}
								firstBody = string(body)
								response.StatusCode = status
								response.Header.Set("Location", "/api/v1/projects/8"+operation)
							}
							return response, nil
						})
						hc := &http.Client{Transport: transport}
						var c *generated.Client
						if kind == "generated" {
							raw, err := generated.NewDefaultClient(base, runtime.WithStdHTTPClient(hc))
							require.NoError(t, err)
							c = raw
						} else {
							wrapped, err := NewWithHTTPClient(base, hc)
							require.NoError(t, err)
							switch kind {
							case "bounded":
								wrapped = wrapped.WithResponseLimit(4096)
							case "scoped":
								wrapped, err = wrapped.WithProjectScope([]string{"id:7"})
								require.NoError(t, err)
							}
							c = wrapped.Client
						}
						edited := false
						err := runCoordinatedCreate(t.Context(), c, root, withResponse, func(_ context.Context, r *http.Request) error {
							edited = true
							// A final per-call editor can restore rewindability.
							// The dispatch boundary must still remove it.
							r.GetBody = func() (io.ReadCloser, error) {
								return io.NopCloser(strings.NewReader(`{"replayed":true}`)), nil
							}
							return nil
						})
						require.True(t, edited)
						require.Equal(t, []string{"POST /api/v1/projects/7" + operation}, requests)
						require.Contains(t, firstBody, "inventory-r4")
						require.False(t, rewindable)
						require.Error(t, err)
						require.Equal(t, status, StatusCode(err))
						require.Nil(t, hc.CheckRedirect)
					})
				}
			}
		}
	}
}

func TestCoordinatedCreateRejectsMissingBody(t *testing.T) {
	calls := 0
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody, Request: r}, nil
	})}
	c, err := NewWithHTTPClient("https://daemon.example", hc)
	require.NoError(t, err)
	for _, root := range []bool{false, true} {
		for _, withResponse := range []bool{false, true} {
			err := runCoordinatedCreate(t.Context(), c.Client, root, withResponse, func(_ context.Context, r *http.Request) error {
				if r.Body != nil {
					_ = r.Body.Close()
				}
				r.Body = http.NoBody
				r.ContentLength = 0
				return nil
			})
			require.Error(t, err)
		}
	}
	require.Zero(t, calls)
}

func TestCoordinatedCreateLeavesOrdinaryRedirectPolicy(t *testing.T) {
	var requests []string
	var bodies []string
	redirects := 0
	hc := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			redirects++
			return nil
		},
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			requests = append(requests, r.Method+" "+r.URL.Path)
			if r.Body == nil {
				return nil, fmt.Errorf("missing ordinary create body")
			}
			defer func() { _ = r.Body.Close() }()
			body, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			bodies = append(bodies, string(body))
			resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody, Request: r}
			if len(requests) == 1 {
				resp.StatusCode = http.StatusTemporaryRedirect
				resp.Header.Set("Location", "/api/v1/projects/8/issues")
			}
			return resp, nil
		}),
	}
	c, err := NewWithHTTPClient("https://daemon.example", hc)
	require.NoError(t, err)
	_, err = c.CreateIssueWithResponse(t.Context(), &generated.CreateIssueRequestOptions{
		PathParams: &generated.CreateIssuePath{ProjectID: "7"},
		Body:       &generated.CreateIssueBody{Title: "Ordinary create"},
		Header:     &generated.CreateIssueHeaders{},
	})
	require.NoError(t, err)
	require.Equal(t, 1, redirects)
	require.Equal(t, []string{"POST /api/v1/projects/7/issues", "POST /api/v1/projects/8/issues"}, requests)
	require.Len(t, bodies, 2)
	require.NotEmpty(t, bodies[0])
	require.Equal(t, bodies[0], bodies[1])
}
