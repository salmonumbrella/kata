package daemon

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.kenn.io/kata/internal/transcript"
)

func TestInvocationIngress(t *testing.T) {
	const sessionID = "123e4567-e89b-42d3-a456-426614174000"
	now := time.Now().UTC()
	valid, err := transcript.FormatInvocation(transcript.Invocation{
		Agent: "codex", SessionID: sessionID, WrittenAt: now.Format(time.RFC3339Nano),
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	stale := "agent=codex; session=" + sessionID + "; at=" + now.Add(-time.Hour).Format(time.RFC3339Nano)
	for _, tc := range []struct {
		name   string
		method string
		values []string
		want   bool
	}{
		{"valid", http.MethodPost, []string{valid}, true},
		{"stale", http.MethodPost, []string{stale}, false},
		{"malformed", http.MethodPost, []string{"bad"}, false},
		{"duplicate", http.MethodPost, []string{valid, valid}, false},
		{"read", http.MethodGet, []string{valid}, false},
		{"absent", http.MethodPost, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), tc.method, "/", nil)
			parent := transcript.Invocation{Agent: "parent"}
			req = req.WithContext(transcript.WithInvocation(req.Context(), &parent))
			for _, value := range tc.values {
				req.Header.Add(transcript.InvocationHeader, value)
			}
			withEventTeammate(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				got, ok := transcript.InvocationFromContext(r.Context())
				if ok != tc.want || (ok && got.SessionID != sessionID) {
					t.Errorf("invocation = %#v, %v", got, ok)
				}
				if len(r.Header.Values(transcript.InvocationHeader)) != 0 {
					t.Error("invocation header survived ingress")
				}
			}), selfAuthenticatedRouteMatcher{}).ServeHTTP(httptest.NewRecorder(), req)
		})
	}
}
