package agentsview

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"time"
)

// AcquireIdentity reads the authenticated archive and principal from API 81 or newer.
func (c *Client) AcquireIdentity(ctx context.Context) (AttributionIdentity, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	get, closeTransport, err := newAttributionConnection(ctx, c.cfg, c.trustPrivate)
	if err != nil {
		return AttributionIdentity{}, err
	}
	defer closeTransport()
	data, err := get(http.MethodGet, "/api/v1/version", nil)
	if err != nil {
		return AttributionIdentity{}, err
	}
	var version struct {
		APIVersion int `json:"api_version"`
	}
	if json.Unmarshal(data, &version) != nil || version.APIVersion < AttributionAPIVersion {
		return AttributionIdentity{}, permanentAttribution(errors.New("unsupported attribution API version"))
	}
	data, err = get(http.MethodGet, "/api/v1/invocations/identity", nil)
	if err != nil {
		return AttributionIdentity{}, err
	}
	identity, err := ParseAttributionIdentity(data)
	if err != nil {
		return AttributionIdentity{}, permanentAttribution(err)
	}
	return identity, nil
}
