package jirasync

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
)

func TestJiraStatusDelivery(t *testing.T) {
	for _, tc := range []struct {
		name               string
		code               int
		blocked, ambiguous bool
		writes             int
	}{
		{"matches", 0, false, false, 0},
		{"moved", 0, true, false, 0},
		{"unavailable", 0, true, false, 0},
		{"stale", 0, false, false, 0},
		{"rejected", 400, true, false, 1},
		{"conflict", 409, false, false, 1},
		{"limited", 429, false, false, 1},
		{"failed", 500, false, true, 1},
		{"lost", 0, false, true, 1}, {"unchanged", 0, false, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _, b, c := fixture(t, "Cloud")
			s, err := (&Adapter{Client: c}).session(b)
			require.NoError(t, err)
			f.postCode = tc.code
			f.lost = tc.name == "lost"
			f.unchanged = tc.name == "unchanged"
			f.unavailable = tc.name == "unavailable"
			if tc.name == "matches" {
				f.category = "done"
			}
			if tc.name == "moved" {
				f.project = "200"
			}
			stale := errors.New("stale intent")
			m := db.IssueStatusMapping{Mapping: db.ImportMapping{ExternalID: "issue:101"}}
			write := func() error {
				_, err := s.WriteStatus(t.Context(), m, "closed", func() error {
					if tc.name == "stale" {
						return stale
					}
					return nil
				})
				return err
			}
			err = write()
			switch tc.name {
			case "matches":
				require.NoError(t, err)
			case "stale":
				require.ErrorIs(t, err, stale)
			default:
				var classified *issuesync.StatusError
				require.ErrorAs(t, err, &classified)
				require.Equal(t, tc.blocked, classified.Blocked)
				require.Equal(t, tc.ambiguous, classified.Ambiguous)
				if tc.code == 429 {
					require.Equal(t, 17., classified.RetryAfter.Seconds())
				}
				if tc.name == "lost" {
					require.NoError(t, write())
				}
			}
			require.Equal(t, tc.writes, f.writes)
		})
	}
}

func TestJiraTransitionPreference(t *testing.T) {
	moves := make([]transition, 3)
	for i, key := range []string{"indeterminate", "new", "done"} {
		moves[i].ID = key
		moves[i].To.ID = []string{"1", "2", "3"}[i]
		moves[i].To.Category.Key = key
	}
	for _, tc := range []struct {
		target string
		count  int
		want   string
	}{
		{"", 3, "new"}, {"", 1, "indeterminate"}, {"1", 3, "indeterminate"}, {"3", 3, ""},
	} {
		move, err := (Config{OpenStatusID: tc.target}).choose(moves[:tc.count], false)
		if tc.want == "" {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
			require.Equal(t, tc.want, move.ID)
		}
	}
}
