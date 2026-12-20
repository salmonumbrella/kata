package db

import (
	"context"
	"encoding/json/v2"
	"strings"
	"time"

	"go.kenn.io/kata/internal/transcript"
)

type modelLookupIdentityKey struct{}

// WithoutModelLookupInvocation prevents derived events from inheriting a request invocation.
func WithoutModelLookupInvocation(ctx context.Context) context.Context {
	return transcript.WithInvocation(ctx, nil)
}

type modelLookupIdentity struct{ archive, principal string }

// WithVerifiedModelLookupIdentity enables enqueueing only while the caller holds
// a verified archive and principal pair. An empty pair disables enqueueing.
func WithVerifiedModelLookupIdentity(ctx context.Context, archive, principal string) context.Context {
	return context.WithValue(ctx, modelLookupIdentityKey{}, modelLookupIdentity{archive, principal})
}

// PendingModelLookup returns local-only queue fields, or nil fields when the
// request is not eligible. It never changes the portable event payload.
func PendingModelLookup(ctx context.Context, kind string, native bool, now time.Time) (any, any) {
	identity, ok := ctx.Value(modelLookupIdentityKey{}).(modelLookupIdentity)
	invocation, marked := transcript.InvocationFromContext(ctx)
	if !ok || !marked || !native || ctx.Value(recurringWriteKey{}) == true || !contributorEvent(kind) || kind == "claim.violated" ||
		identity.archive == "" || identity.principal == "" || len(identity.archive) > 512 || len(identity.principal) > 512 ||
		strings.TrimSpace(identity.archive) != identity.archive || strings.TrimSpace(identity.principal) != identity.principal || invocation.Validate(now) != nil {
		return nil, nil
	}
	due := now.UTC().Format("2006-01-02T15:04:05.000Z")
	value, err := json.Marshal(struct {
		State     string `json:"state"`
		ArchiveID string `json:"archive_id"`
		Principal string `json:"principal"`
		Agent     string `json:"agent"`
		SessionID string `json:"session_id"`
		CallID    string `json:"call_id,omitempty"`
		WrittenAt string `json:"written_at"`
		QueuedAt  string `json:"queued_at"`
		Attempts  int    `json:"attempts"`
	}{"pending", identity.archive, identity.principal, invocation.Agent, invocation.SessionID, invocation.CallID, invocation.WrittenAt, due, 0})
	if err != nil {
		return nil, nil
	}
	return string(value), due
}
