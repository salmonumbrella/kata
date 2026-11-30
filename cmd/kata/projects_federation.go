package main

import (
	"cmp"
	"fmt"
	"io"
	"slices"
	"strings"

	"go.kenn.io/kata/internal/textsafe"
)

const projectsFederationFooter = "Locally recorded view from this daemon, not a live check or global inventory. " +
	"Details: kata federation status --project <name>; owner-only: kata federation bridge status --project <name>"

// Agent and human sentinels. They keep an unavailable value distinct from an
// empty one.
const (
	federationNone        = "none"
	federationUnknown     = "unknown"
	federationWithheld    = "withheld"
	federationUnavailable = "unavailable"
)

type projectFederationSummary struct {
	Role                 string `json:"role"`
	ConnectionState      string `json:"connection_state"`
	RootAuthorityUID     string `json:"root_authority_uid"`
	LastSuccessfulSyncAt string `json:"last_successful_sync_at"`
	Upstream             *struct {
		Catalog struct {
			Status string `json:"status"`
			Name   string `json:"name"`
		} `json:"catalog"`
		InstanceUID string `json:"instance_uid"`
		ProjectUID  string `json:"project_uid"`
		ProjectName string `json:"project_name"`
	} `json:"upstream"`
}

type projectFederationRow struct {
	ID         int64
	UID        string
	Name       string
	Federation *projectFederationSummary
}

// catalogStatus is the immediate upstream's catalog status, or "" when the
// project has no upstream.
func (s *projectFederationSummary) catalogStatus() string {
	if s == nil {
		return federationUnavailable
	}
	if s.Upstream == nil {
		return ""
	}
	return s.Upstream.Catalog.Status
}

func (s *projectFederationSummary) lastSync() string {
	if s == nil {
		return federationUnavailable
	}
	if s.LastSuccessfulSyncAt == "" {
		return "never"
	}
	return s.LastSuccessfulSyncAt
}

// agentFields are the federation columns appended to the existing agent row.
func (r projectFederationRow) agentFields() []agentField {
	s := r.Federation
	role, state, catalogStatus, catalog := federationUnavailable, federationUnavailable, federationUnavailable, federationUnavailable
	upstreamUID, upstreamName, root := federationUnavailable, federationUnavailable, federationUnavailable
	if s != nil {
		role, state = orSentinel(s.Role, federationUnknown), orSentinel(s.ConnectionState, federationUnknown)
		catalogStatus, catalog = federationNone, federationNone
		upstreamUID, upstreamName = federationNone, federationNone
		root = federationNone
		if s.Upstream != nil {
			catalogStatus = orSentinel(s.Upstream.Catalog.Status, federationUnknown)
			switch s.Upstream.Catalog.Status {
			case "known":
				catalog = orSentinel(s.Upstream.Catalog.Name, federationUnknown)
			case "unconfigured":
				catalog = federationNone
			case federationWithheld:
				catalog = federationWithheld
			default:
				catalog = federationUnknown
			}
			upstreamUID = orSentinel(s.Upstream.ProjectUID, federationUnknown)
			switch {
			case s.Upstream.ProjectName != "":
				upstreamName = s.Upstream.ProjectName
			case s.Upstream.Catalog.Status == federationWithheld:
				upstreamName = federationWithheld
			default:
				upstreamName = federationUnknown
			}
		}
		switch {
		case s.RootAuthorityUID != "":
			root = s.RootAuthorityUID
		case s.Upstream != nil:
			root = federationUnknown
		}
	}
	return []agentField{
		agentRowField("uid", r.UID),
		agentRowField("role", role),
		agentRowField("state", state),
		agentRowField("catalog_status", catalogStatus),
		agentRowField("catalog", catalog),
		agentRowField("upstream_project_uid", upstreamUID),
		agentRowField("upstream_project", upstreamName),
		agentRowField("root_authority", root),
		agentRowField("last_sync", r.Federation.lastSync()),
	}
}

func orSentinel(value, sentinel string) string {
	if strings.TrimSpace(value) == "" {
		return sentinel
	}
	return value
}

// Display buckets, in the order they print after the named catalogs.
const (
	federationBucketLocal       = "standalone and root"
	federationBucketUnconfig    = "catalog unconfigured"
	federationBucketUnknown     = "catalog unknown"
	federationBucketWithheld    = "catalog withheld"
	federationBucketUnavailable = "summary unavailable"
)

var federationBucketOrder = []string{
	federationBucketLocal, federationBucketUnconfig, federationBucketUnknown,
	federationBucketWithheld, federationBucketUnavailable,
}

// group names the display group of a row. Named catalogs group by their
// recorded catalog name; every other state keeps its own bucket so unrelated
// projects with an unknown catalog are never presented as one hub.
func (r projectFederationRow) group() (name string, named bool) {
	if r.Federation == nil {
		return federationBucketUnavailable, false
	}
	switch r.Federation.catalogStatus() {
	case "":
		return federationBucketLocal, false
	case "known":
		if r.Federation.Upstream.Catalog.Name != "" {
			return r.Federation.Upstream.Catalog.Name, true
		}
		return federationBucketUnknown, false
	case "unconfigured":
		return federationBucketUnconfig, false
	case federationWithheld:
		return federationBucketWithheld, false
	default:
		return federationBucketUnknown, false
	}
}

// writeProjectsFederation prints projects grouped by immediate upstream
// catalog. Named catalogs sort first by name, then the fixed buckets; rows sort
// by local name then UID.
func writeProjectsFederation(w io.Writer, rows []projectFederationRow) error {
	type entry struct {
		row   projectFederationRow
		group string
		named bool
	}
	entries := make([]entry, 0, len(rows))
	for _, row := range rows {
		group, named := row.group()
		entries = append(entries, entry{row, group, named})
	}
	rank := func(e entry) int {
		if e.named {
			return -1
		}
		return slices.Index(federationBucketOrder, e.group)
	}
	slices.SortFunc(entries, func(a, b entry) int {
		return cmp.Or(
			cmp.Compare(rank(a), rank(b)),
			cmp.Compare(a.group, b.group),
			cmp.Compare(a.row.Name, b.row.Name),
			cmp.Compare(a.row.UID, b.row.UID),
		)
	})
	previous := ""
	for i, e := range entries {
		if i == 0 || e.group != previous || (e.named != entries[i-1].named) {
			if i > 0 {
				if _, err := fmt.Fprintln(w); err != nil {
					return err
				}
			}
			heading := e.group
			if e.named {
				heading = "catalog " + textsafe.Line(e.group)
			}
			if _, err := fmt.Fprintf(w, "%s:\n", heading); err != nil {
				return err
			}
			previous = e.group
		}
		if err := writeProjectFederationRow(w, e.row); err != nil {
			return err
		}
	}
	if len(entries) > 0 {
		if _, err := fmt.Fprintln(w); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintln(w, projectsFederationFooter)
	return err
}

func writeProjectFederationRow(w io.Writer, r projectFederationRow) error {
	s := r.Federation
	role, state := federationUnavailable, federationUnavailable
	if s != nil {
		role, state = orSentinel(s.Role, federationUnknown), orSentinel(s.ConnectionState, federationUnknown)
	}
	if _, err := fmt.Fprintf(w, "  %d  %s  uid=%s  role=%s  state=%s  last_sync=%s\n",
		r.ID, textsafe.Line(r.Name), textsafe.Line(r.UID), textsafe.Line(role), textsafe.Line(state),
		textsafe.Line(r.Federation.lastSync())); err != nil {
		return err
	}
	if s == nil {
		return nil
	}
	var details []string
	if s.Upstream != nil {
		if s.Upstream.ProjectName != "" {
			details = append(details, "upstream_project="+textsafe.Line(s.Upstream.ProjectName))
		}
		if s.Upstream.ProjectUID != "" {
			details = append(details, "upstream_project_uid="+textsafe.Line(s.Upstream.ProjectUID))
		}
	}
	if s.RootAuthorityUID != "" {
		details = append(details, "root_authority="+textsafe.Line(s.RootAuthorityUID))
	}
	if len(details) == 0 {
		return nil
	}
	_, err := fmt.Fprintf(w, "      %s\n", strings.Join(details, "  "))
	return err
}
