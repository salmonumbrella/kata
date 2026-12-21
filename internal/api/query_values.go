package api //nolint:revive // wire-types package

import (
	"net/url"

	"github.com/danielgtaylor/huma/v2"
)

// URL.Query discards malformed pairs; ParseQuery must succeed before omission
// can mean an unrestricted selection or an absent predicate.
func queryValues(ctx huma.Context) (url.Values, error) {
	requestURL := ctx.URL()
	q, err := url.ParseQuery(requestURL.RawQuery)
	if err != nil {
		return nil, NewError(400, "validation", "invalid query encoding", "", nil)
	}
	return q, nil
}
