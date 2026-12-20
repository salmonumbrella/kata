package db

import (
	"testing"
	"time"

	"go.kenn.io/kata/internal/transcript"
)

func TestPendingModelLookupRequiresVerifiedIdentityAndNativeMarker(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 123000000, time.UTC)
	ctx := transcript.WithInvocation(t.Context(), &transcript.Invocation{Agent: "claude", SessionID: "00000000-0000-4000-8000-000000000001", WrittenAt: now.Format(time.RFC3339Nano)})
	if lookup, _ := PendingModelLookup(ctx, "issue.created", true, now); lookup != nil {
		t.Fatal("queued without verified identity")
	}
	ctx = WithVerifiedModelLookupIdentity(ctx, "archive", "principal")
	if lookup, due := PendingModelLookup(ctx, "issue.created", true, now); lookup == nil || due != "2026-01-02T03:04:05.123Z" {
		t.Fatalf("expected pending lookup and fixed-width due time, got %v %v", lookup, due)
	}
	derived := WithoutModelLookupInvocation(ctx)
	for _, kind := range []string{"issue.unlabeled", "claim.released"} {
		if lookup, due := PendingModelLookup(derived, kind, true, now); lookup != nil || due != nil {
			t.Fatalf("derived %s queued: %v %v", kind, lookup, due)
		}
	}
	if lookup, _ := PendingModelLookup(ctx, "issue.closed", true, now); lookup == nil {
		t.Fatal("clearing the derived context changed the original request")
	}
	for _, tc := range []struct {
		kind   string
		native bool
	}{{"issue.created", false}, {"claim.violated", true}, {"project.created", true}} {
		if lookup, _ := PendingModelLookup(ctx, tc.kind, tc.native, now); lookup != nil {
			t.Fatalf("unexpected lookup for %+v", tc)
		}
	}
}
