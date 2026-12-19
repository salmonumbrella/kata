package db

import (
	"context"
	"errors"
	"testing"
)

func TestProjectReadAuthoritySynthetic(t *testing.T) {
	owner := WithProjectAccessReadTransactionCheck(t.Context(), func(_ context.Context, _ Transaction, _ string) error {
		return nil
	})
	denied := WithProjectAccessReadTransactionCheck(t.Context(), func(_ context.Context, _ Transaction, _ string) error {
		return ErrNotFound
	})
	for _, tc := range []struct {
		name       string
		ctx        context.Context
		wantDenied bool
	}{
		{"absent", t.Context(), true},
		{"explicit owner", owner, false},
		{"denied", denied, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckProjectAccessReadTransaction(tc.ctx, nil, "synthetic-project")
			if errors.Is(err, ErrNotFound) != tc.wantDenied || (err != nil && !errors.Is(err, ErrNotFound)) {
				t.Fatalf("read authority error = %v, want denied %v", err, tc.wantDenied)
			}
		})
	}
}
