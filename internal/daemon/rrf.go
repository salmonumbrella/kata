package daemon

import (
	"fmt"
	"sort"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kit/search/rrf"
)

type searchMode string

const (
	modeLexical  searchMode = "lexical"
	modeHybrid   searchMode = "hybrid"
	modeSemantic searchMode = "semantic"
)

const rrfK = 60

// resolveMode maps a requested mode string and whether embeddings are
// configured to the effective mode. An explicit hybrid/semantic request that
// cannot be served (unconfigured) returns an error so the handler can reply
// 400; "auto"/"" silently resolves to hybrid-when-configured, else lexical.
func resolveMode(requested string, configured bool) (searchMode, error) {
	switch requested {
	case "", "auto":
		if configured {
			return modeHybrid, nil
		}
		return modeLexical, nil
	case "lexical":
		return modeLexical, nil
	case "hybrid", "semantic":
		if !configured {
			return modeLexical, fmt.Errorf("mode %q is unavailable: embeddings are not configured", requested)
		}
		return searchMode(requested), nil
	default:
		return modeLexical, fmt.Errorf("unknown mode %q (want auto|lexical|hybrid|semantic)", requested)
	}
}

// mergeRRF fuses two ranked legs with reciprocal rank fusion (k=60, equal
// weights), deduping by issue UID and unioning matched_in. After sorting by
// score, updated_at and issue ID, title matches take precedence over matches
// whose only lexical field is comments. Score remains the raw RRF score.
func mergeRRF(lexical, vector []db.SearchCandidate, limit int) ([]db.SearchCandidate, error) {
	type agg struct {
		issue   db.Issue
		remote  bool
		matched map[string]bool
	}
	byID := map[string]agg{}
	add := func(leg []db.SearchCandidate) []string {
		keys := make([]string, len(leg))
		for position, c := range leg {
			keys[position] = c.Issue.UID
			a, exists := byID[c.Issue.UID]
			if !exists {
				a = agg{issue: c.Issue, remote: c.Remote, matched: map[string]bool{}}
				byID[c.Issue.UID] = a
			}
			for _, m := range c.MatchedIn {
				a.matched[m] = true
			}
		}
		return keys
	}
	hits, err := rrf.Fuse(rrfK, []rrf.Leg[string]{
		{Name: "lexical", Weight: 1, Keys: add(lexical)},
		{Name: "semantic", Weight: 1, Keys: add(vector)},
	})
	if err != nil {
		return nil, err
	}

	out := make([]db.SearchCandidate, 0, len(byID))
	for _, hit := range hits {
		a := byID[hit.Key]
		matched := make([]string, 0, len(a.matched))
		for m := range a.matched {
			matched = append(matched, m)
		}
		sort.Strings(matched)
		out = append(out, db.SearchCandidate{Issue: a.issue, Score: hit.Score, MatchedIn: matched, Remote: a.remote})
	}
	// Deterministic order: RRF score desc, then most-recently-updated first,
	// then issue id asc as the final tiebreak (matches the design note).
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		if !out[i].Issue.UpdatedAt.Equal(out[j].Issue.UpdatedAt) {
			return out[i].Issue.UpdatedAt.After(out[j].Issue.UpdatedAt)
		}
		return out[i].Issue.ID < out[j].Issue.ID
	})
	// Refill only the affected positions so body and semantic-only matches
	// keep their fused ranks, including at the limit boundary.
	positions := make([]int, 0, len(out))
	var titles, comments []db.SearchCandidate
	for i, hit := range out {
		fields := byID[hit.Issue.UID].matched
		switch {
		case fields["title"]:
			titles = append(titles, hit)
		case fields["comments"] && !fields["body"]:
			comments = append(comments, hit)
		default:
			continue
		}
		positions = append(positions, i)
	}
	if len(titles) > 0 && len(comments) > 0 {
		for i, hit := range append(titles, comments...) {
			out[positions[i]] = hit
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// mergeLexical orders each issue by its best rank and preserves that source's score.
func mergeLexical(local, hub []db.SearchCandidate, limit int) []db.SearchCandidate {
	seen := make(map[string]bool, len(local)+len(hub))
	var result []db.SearchCandidate
	for rank := 0; rank < max(len(local), len(hub)); rank++ {
		for _, leg := range [][]db.SearchCandidate{local, hub} {
			if rank >= len(leg) {
				continue
			}
			hit := leg[rank]
			if seen[hit.Issue.UID] {
				continue
			}
			seen[hit.Issue.UID] = true
			result = append(result, hit)
			if limit > 0 && len(result) == limit {
				return result
			}
		}
	}
	return result
}
