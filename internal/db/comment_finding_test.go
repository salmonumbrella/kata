package db

import "testing"

func TestValidateFindingMetadata(t *testing.T) {
	tests := []struct {
		name     string
		severity string
		scope    string
		key      string
		wantErr  bool
	}{
		{name: "valid blocker", severity: "blocker", scope: "internal/db/comments.go:10-20", key: "terra-r1-1"},
		{name: "valid major", severity: "major", scope: "docs/design.md", key: "sonnet-r2-3"},
		{name: "valid nit without optional fields", severity: "nit"},
		{name: "invalid severity", severity: "critical", wantErr: true},
		{name: "missing severity", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := ValidateFindingMetadata(tt.severity, tt.scope, tt.key); (err != nil) != tt.wantErr {
				t.Fatalf("ValidateFindingMetadata() error = %v, wantErr %t", err, tt.wantErr)
			}
		})
	}
}
