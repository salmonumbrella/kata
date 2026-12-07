package db

import "testing"

func TestValidateCommentFinding(t *testing.T) {
	const target = "01AAAAAAAAAAAAAAAAAAAAAAAA"
	tests := []struct {
		name        string
		replyTo     string
		replyKind   string
		severity    string
		scope       string
		key         string
		disposition string
		wantErr     bool
	}{
		{name: "plain comment"},
		{name: "blocker with line range", severity: "blocker", scope: "internal/db/comments.go:10-20", key: "terra-r1-1"},
		{name: "major with L range", severity: "major", scope: "internal/db/comments.go:L10-L20"},
		{name: "major with single line", severity: "major", scope: "internal/db/comments.go:L7"},
		{name: "nit with section", severity: "nit", scope: "docs/design.md#Storage", key: "sonnet-r2-3"},
		{name: "section containing a colon", severity: "nit", scope: "Upgrade: rollback"},
		{name: "invalid severity", severity: "critical", wantErr: true},
		{name: "scope without severity", scope: "a.go:1", wantErr: true},
		{name: "key without severity", key: "k", wantErr: true},
		{name: "reversed line range", severity: "major", scope: "a.go:20-10", wantErr: true},
		{name: "zero line", severity: "major", scope: "a.go:0", wantErr: true},
		{name: "open line range", severity: "major", scope: "a.go:10-", wantErr: true},
		{name: "line range without path", severity: "major", scope: ":10", wantErr: true},
		{name: "untrimmed scope", severity: "major", scope: " a.go", wantErr: true},
		{name: "scope with newline", severity: "major", scope: "a.go\nb.go", wantErr: true},
		{name: "key with space", severity: "major", key: "round 1", wantErr: true},
		{name: "finding as reply", replyTo: target, replyKind: "reply", severity: "major", wantErr: true},
		{name: "accepted risk reply", replyTo: target, replyKind: "reply", disposition: "accepted_risk"},
		{name: "accepted risk on root", disposition: "accepted_risk", wantErr: true},
		{name: "accepted risk on confirm", replyTo: target, replyKind: "confirm", disposition: "accepted_risk", wantErr: true},
		{name: "unknown disposition", replyTo: target, replyKind: "reply", disposition: "declined", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateCommentFinding(tt.replyTo, tt.replyKind, CommentFinding{FindingSeverity: tt.severity, FindingScope: tt.scope, FindingKey: tt.key, FindingDisposition: tt.disposition})
			if (err != nil) != tt.wantErr {
				t.Fatalf("ValidateCommentFinding() error = %v, wantErr %t", err, tt.wantErr)
			}
		})
	}
}
