package agentsview

import "testing"

func TestAttributionResponses(t *testing.T) {
	for _, tc := range []struct {
		body  string
		valid bool
	}{
		{`{"state":"recorded","agent":"amp","model":"example-model","matched_by":"window"}`, true},
		{`{"state":"unavailable","reason":"not_ingested"}`, true},
		{`{"state":"recorded","agent":"codex","model":"example-model","matched_by":"window"}`, false},
		{`{"state":"recorded","agent":"amp","model":"   ","matched_by":"window"}`, false},
		{`{"state":"recorded","agent":"amp","model":"ex\u0000ample","matched_by":"window"}`, false},
		{`{"state":"recorded","agent":"amp","model":"example","matched_by":"call_id"}`, false},
		{`{"state":"unavailable","reason":"unknown"}`, false},
		{`{"state":"unavailable","reason":"not_ingested","model":null}`, false},
		{`{"state":"unavailable","reason":"not_ingested","reason":"clock"}`, false},
	} {
		_, err := ParseInvocationModelResponse([]byte(tc.body), "amp")
		if (err == nil) != tc.valid {
			t.Errorf("response %s: error = %v", tc.body, err)
		}
	}
}

func TestRecordedModelIsTrimmed(t *testing.T) {
	response, err := ParseInvocationModelResponse([]byte(`{"state":"recorded","agent":"amp","model":" \t example-model \n","matched_by":"window"}`), "amp")
	if err != nil {
		t.Fatal(err)
	}
	if response.Model != "example-model" {
		t.Errorf("model = %q, want example-model", response.Model)
	}
}

func TestAttributionIdentityAndRequest(t *testing.T) {
	if _, err := ParseAttributionIdentity([]byte(`{"archive_id":"archive","principal":"user"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseAttributionIdentity([]byte(`{"archive_id":"archive"}`)); err == nil {
		t.Fatal("missing principal accepted")
	}
	r := InvocationModelRequest{Agent: "amp", SessionID: "session", At: "2026-01-01T00:00:00Z", ArchiveID: "archive", Principal: "user"}
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	r.Agent = ""
	if err := r.Validate(); err == nil {
		t.Fatal("missing agent accepted")
	}
}
