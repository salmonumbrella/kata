package db

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/kata/internal/transcript"
)

// NormalizeModelLookupResult validates labels at the storage boundary.
func NormalizeModelLookupResult(state, reason, model, harness, matchedBy string) (string, string, error) {
	if state == "unavailable" && reason != "" && model == "" && harness == "" && matchedBy == "" {
		return state, model, nil
	}
	model = strings.TrimSpace(model)
	if state != "recorded" || reason != "" || len(model) == 0 || len(model) > 128 || !utf8.ValidString(model) || strings.ContainsFunc(model, unicode.IsControl) || !transcript.ValidAgent(harness) || matchedBy != "window" {
		return "", "", errors.New("invalid model lookup result")
	}
	return "verified", model, nil
}

// ModelLookupClaim contains a sensitive local queue request and its fencing token.
type ModelLookupClaim struct {
	UID     string
	Request string
	Token   string
}

// ModelLookupStore is the shared worker contract for local lookup queues.
type ModelLookupStore interface {
	ClaimModelLookup(context.Context, string, string, time.Duration) (*ModelLookupClaim, error)
	GuardModelLookup(context.Context, string, string) (bool, error)
	FinishModelLookup(context.Context, string, string, string, string, string, string, string) (bool, error)
	RetryModelLookup(context.Context, string, string, time.Duration) (bool, error)
	ExpireModelLookups(context.Context) (int64, error)
}
