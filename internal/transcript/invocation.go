package transcript

import (
	"errors"
	"strings"
	"time"
)

// InvocationHeader is a one-hop request marker; it is not portable evidence.
const InvocationHeader = "X-Kata-Invocation"

// MaxInvocationHeaderBytes bounds the invocation header size.
const MaxInvocationHeaderBytes = 1024

// InvocationClockSkew bounds acceptable invocation timestamp skew.
const InvocationClockSkew = 5 * time.Minute

// Invocation identifies the session and the CLI's write time. CallID is only
// populated from an explicitly configured harness mapping.
type Invocation struct {
	Agent     string `json:"agent"`
	SessionID string `json:"session_id"`
	WrittenAt string `json:"written_at"`
	CallID    string `json:"call_id,omitempty"`
}

// Validate checks coordinates, a fractional RFC3339 timestamp, and freshness.
func (v Invocation) Validate(now time.Time) error {
	if err := (Transcript{Agent: v.Agent, SessionID: v.SessionID}).Validate(); err != nil {
		return err
	}
	if len(v.CallID) > 128 || (v.CallID != "" && !sessionIDPattern.MatchString(v.CallID)) {
		return errors.New("invalid invocation call ID")
	}
	parsed, err := time.Parse(time.RFC3339Nano, v.WrittenAt)
	if err != nil || parsed.Before(now.Add(-InvocationClockSkew)) || parsed.After(now.Add(InvocationClockSkew)) {
		return errors.New("invalid or stale invocation timestamp")
	}
	return nil
}

// FormatInvocation validates and serializes a marker for an HTTP header.
func FormatInvocation(v Invocation, now time.Time) (string, error) {
	if err := v.Validate(now); err != nil {
		return "", err
	}
	value := "agent=" + v.Agent + "; session=" + v.SessionID + "; at=" + v.WrittenAt
	if v.CallID != "" {
		value += "; call=" + v.CallID
	}
	if len(value) > MaxInvocationHeaderBytes {
		return "", errors.New("invalid invocation marker")
	}
	return value, nil
}

// ParseInvocation rejects malformed, unknown, duplicate and unsafe fields.
func ParseInvocation(value string, now time.Time) (Invocation, error) {
	var v Invocation
	if len(value) == 0 || len(value) > MaxInvocationHeaderBytes || strings.ContainsAny(value, "\r\n") {
		return v, errors.New("invalid invocation marker")
	}
	parts := strings.Split(value, "; ")
	if len(parts) < 3 || len(parts) > 4 {
		return v, errors.New("invalid invocation marker")
	}
	fields := []struct {
		prefix string
		target *string
	}{
		{"agent=", &v.Agent}, {"session=", &v.SessionID}, {"at=", &v.WrittenAt},
	}
	if len(parts) == 4 {
		fields = append(fields, struct {
			prefix string
			target *string
		}{"call=", &v.CallID})
	}
	for i, field := range fields {
		if !strings.HasPrefix(parts[i], field.prefix) {
			return Invocation{}, errors.New("invalid invocation marker")
		}
		*field.target = strings.TrimPrefix(parts[i], field.prefix)
		if *field.target == "" || strings.ContainsAny(*field.target, ";=\r\n") {
			return Invocation{}, errors.New("invalid invocation marker")
		}
	}
	if err := v.Validate(now); err != nil {
		return Invocation{}, err
	}
	return v, nil
}
