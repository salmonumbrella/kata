package api //nolint:revive // wire-types package

import (
	"net/url"
	"slices"
	"strconv"

	"github.com/danielgtaylor/huma/v2"
)

// Resolve preserves empty meta_bool values for validation. Huma skips the
// entire slice when the first value is empty.
func (in *ListIssuesRequest) Resolve(ctx huma.Context) []error {
	q, err := cronQueryValues(ctx)
	in.MetaBool = q["meta_bool"]
	return slices.DeleteFunc([]error{err}, func(e error) bool { return e == nil })
}

// Resolve preserves the complete explicit project set and rejects empty sets
// before they can accidentally become an unrestricted global query.
func (in *ListAllIssuesRequest) Resolve(ctx huma.Context) []error {
	q, err := cronQueryValues(ctx)
	if err != nil {
		return []error{err}
	}
	in.MetaBool = q["meta_bool"]
	if q.Has("project_ids") && q.Has("project_id") {
		return []error{NewError(400, "validation", "project_id and project_ids are mutually exclusive", "", nil)}
	}
	in.ProjectIDs, err = parseProjectIDs(q)
	if err != nil {
		return []error{err}
	}
	return nil
}

// parseProjectIDs reads a repeated project_ids selector; nil means omitted.
func parseProjectIDs(q url.Values) ([]int64, error) {
	if !q.Has("project_ids") {
		return nil, nil
	}
	ids := make([]int64, 0, len(q["project_ids"]))
	for _, raw := range q["project_ids"] {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 {
			return nil, NewError(400, "validation", "project_ids must contain positive integers", "", nil)
		}
		ids = append(ids, id)
	}
	return ids, nil
}
