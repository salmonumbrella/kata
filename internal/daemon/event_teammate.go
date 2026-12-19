package daemon

import (
	"net/http"
	"time"

	"go.kenn.io/kata/internal/agentsview"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/teammate"
	"go.kenn.io/kata/internal/teammate/selection"
	"go.kenn.io/kata/internal/transcript"
)

// withEventTeammate runs after general authentication. Self-authenticating
// claim routes validate contribution when they resolve their principal.
// Contribution never supplies a principal or any comment/routing identity.
func withEventTeammate(next http.Handler, selfAuthenticated selfAuthenticatedRouteMatcher) http.Handler {
	return withEventTeammateIdentity(next, selfAuthenticated, nil, false)
}

// Admission captures a current snapshot locally. A write admitted before reload
// may finish with that identity; reload prevents subsequent snapshot capture.
func withEventTeammateIdentity(next http.Handler, selfAuthenticated selfAuthenticatedRouteMatcher, service *agentsview.Service, enabled bool) http.Handler {
	return withEventTeammateIdentityReady(next, selfAuthenticated, service, func() bool { return enabled })
}

func withEventTeammateIdentityReady(next http.Handler, selfAuthenticated selfAuthenticatedRouteMatcher, service *agentsview.Service, ready func() bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handle := ""
		var invocation *transcript.Invocation
		switch r.Method {
		case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
			values := r.Header.Values(transcript.InvocationHeader)
			if len(values) == 1 {
				if parsed, err := transcript.ParseInvocation(values[0], time.Now()); err == nil {
					invocation = &parsed
				}
			}
			if _, present := r.Header[http.CanonicalHeaderKey(selection.Header)]; present {
				handle = r.Header.Get(selection.Header)
				if !selfAuthenticated.matches(r) {
					if err := teammate.Validate(handle); err != nil {
						api.WriteEnvelope(w, http.StatusBadRequest, "invalid_teammate", err.Error())
						return
					}
				}
			}
		}
		// Each request owns its contribution, even if the daemon's parent
		// context inherited a selection when it was launched.
		// The marker is one-hop only, including when this request is proxied.
		r.Header.Del(transcript.InvocationHeader)
		ctx := transcript.WithInvocation(r.Context(), invocation)
		// Clear any inherited identity as well as the one-hop invocation.
		ctx = db.WithVerifiedModelLookupIdentity(ctx, "", "")
		if ready != nil && ready() && invocation != nil && service != nil {
			if snapshot, ok := service.IdentitySnapshot(); ok {
				ctx = db.WithVerifiedModelLookupIdentity(ctx, snapshot.Identity.ArchiveID, snapshot.Identity.Principal)
			}
		}
		r = r.WithContext(selection.WithRequest(ctx, handle))
		next.ServeHTTP(w, r)
	})
}
