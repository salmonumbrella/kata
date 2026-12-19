package issuesync

import "time"

// StatusObservation contains a verified provider read, separate from content.
// RawStatus distinguishes provider substates and a null Notion status.
type StatusObservation struct {
	RawStatus    *string
	Status       string
	ClosedReason string
	ClosedAt     *time.Time
	Version      time.Time
	Locator      string
	// SupersedesPending marks a fresh read of the next open occurrence
	// when servicing a close for the previous occurrence.
	SupersedesPending bool
}

// StatusError classifies delivery failures without displaying remote response
// bodies or transport diagnostics that could contain credentials.
type StatusError struct {
	Message    string
	HTTPStatus int
	RetryAfter time.Duration
	// RateLimited marks a provider rate limit whose HTTP status would otherwise read as another failure.
	RateLimited bool
	AuthFailure bool
	Ambiguous   bool
	Blocked     bool
	Cause       error
	// Observed is a verified read made before a blocked write. It updates the
	// provider checkpoint without acknowledging the pending local event.
	Observed *StatusObservation
}

func (e *StatusError) Error() string { return e.Message }

func (e *StatusError) Unwrap() error { return e.Cause }
