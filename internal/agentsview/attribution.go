package agentsview

import (
	"encoding/json/v2"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/kata/internal/transcript"
)

// AttributionAPIVersion is the first version with connection-bound identity.
const AttributionAPIVersion = 81
const maxAttributionResponseBytes = 16 << 10

// AttributionIdentity is the archive and authenticated principal for a connection.
type AttributionIdentity struct {
	ArchiveID string `json:"archive_id"`
	Principal string `json:"principal"`
}

// InvocationModelRequest identifies a write within the bound archive.
type InvocationModelRequest struct {
	Agent     string `json:"agent"`
	SessionID string `json:"session_id"`
	At        string `json:"at"`
	CallID    string `json:"call_id,omitempty"`
	ArchiveID string `json:"archive_id"`
	Principal string `json:"principal"`
}

// InvocationModelResponse is a recorded model or an unavailable reason.
type InvocationModelResponse struct {
	State     string `json:"state"`
	Agent     string `json:"agent,omitempty"`
	Model     string `json:"model,omitempty"`
	MatchedBy string `json:"matched_by,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

func safeText(s string, limit int) bool {
	return len(s) > 0 && len(s) <= limit && utf8.ValidString(s) && strings.TrimSpace(s) == s && !strings.ContainsFunc(s, unicode.IsControl)
}

// Validate checks the archive and principal identifiers.
func (v AttributionIdentity) Validate() error {
	if !safeText(v.ArchiveID, 512) || !safeText(v.Principal, 512) {
		return errors.New("invalid attribution identity")
	}
	return nil
}

// Validate checks the request identity and invocation coordinates.
func (v InvocationModelRequest) Validate() error {
	if err := (AttributionIdentity{v.ArchiveID, v.Principal}).Validate(); err != nil {
		return err
	}
	if err := (transcript.Transcript{Agent: v.Agent, SessionID: v.SessionID}).Validate(); err != nil {
		return err
	}
	if _, err := time.Parse(time.RFC3339Nano, v.At); err != nil {
		return errors.New("invalid invocation time")
	}
	if v.CallID != "" && !safeText(v.CallID, 128) {
		return errors.New("invalid call ID")
	}
	return nil
}

// ParseAttributionIdentity rejects unknown, duplicate, missing and invalid fields.
func ParseAttributionIdentity(data []byte) (AttributionIdentity, error) {
	var v AttributionIdentity
	if len(data) > maxAttributionResponseBytes || json.Unmarshal(data, &v, json.RejectUnknownMembers(true)) != nil || v.Validate() != nil {
		return AttributionIdentity{}, errors.New("invalid attribution identity response")
	}
	return v, nil
}

// ParseInvocationModelResponse validates the complete response against the requested harness.
func ParseInvocationModelResponse(data []byte, requestedAgent string) (InvocationModelResponse, error) {
	var v InvocationModelResponse
	bad := func() (InvocationModelResponse, error) {
		return InvocationModelResponse{}, errors.New("invalid invocation model response")
	}
	if len(data) > maxAttributionResponseBytes || !transcript.ValidAgent(requestedAgent) || json.Unmarshal(data, &v, json.RejectUnknownMembers(true)) != nil {
		return bad()
	}
	// Check field presence separately: even an empty or null contradictory field is invalid.
	var fields map[string]any
	if json.Unmarshal(data, &fields) != nil || fields == nil {
		return bad()
	}
	switch v.State {
	case "recorded":
		v.Model = strings.TrimSpace(v.Model)
		if len(fields) != 4 || v.Agent != requestedAgent || !transcript.ValidAgent(v.Agent) || !safeText(v.Model, 128) || v.MatchedBy != "window" {
			return bad()
		}
		for _, k := range []string{"state", "agent", "model", "matched_by"} {
			if _, ok := fields[k]; !ok {
				return bad()
			}
		}
	case "unavailable":
		if len(fields) != 2 {
			return bad()
		}
		if _, ok := fields["reason"]; !ok {
			return bad()
		}
		switch v.Reason {
		case "archive_mismatch", "not_ingested", "session_not_found", "redacted", "session_ambiguous", "incomplete", "ambiguous", "not_found", "no_model", "synthetic", "inherited", "clock":
		default:
			return bad()
		}
	default:
		return bad()
	}
	return v, nil
}
