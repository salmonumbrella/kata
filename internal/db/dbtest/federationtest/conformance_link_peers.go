package federationtest

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// A scoped link replay finds an issue's link history through event_link_peers,
// so the index must name every issue a link event reads a link end from, and
// follow the event when its row changes or goes.
func CheckEventLinkPeers(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	q := store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
		QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	})
	origin := mustUID(t)
	names := map[string]string{}
	name := func(label string) string {
		if _, ok := names[label]; !ok {
			names[label] = mustUID(t)
		}
		return names[label]
	}
	// <self> is the event's own issue; <a> to <h> are other issues.
	fill := func(payload string) string {
		for _, label := range []string{"self", "a", "b", "c", "d", "e", "f", "g", "h"} {
			payload = strings.ReplaceAll(payload, "<"+label+">", name(label))
		}
		return payload
	}
	clock := int64(9_000_000_000_000)
	insert := func(kind, related, payload string) string {
		t.Helper()
		clock++
		self := name("self")
		event := NewRemoteEvent(t, project, &self, kind, "writer", origin, clock, jsontext.Value(fill(payload)))
		var relatedUID *string
		if related != "" {
			value := name(related)
			relatedUID = &value
		}
		_, err := q.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,related_issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash,created_at)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`, event.EventUID, origin, project.ID, project.Name, self, relatedUID, kind, event.Actor, fill(payload), clock, event.HLCCounter, event.ContentHash, event.CreatedAt.Format(db.EventTimestampFormat))
		require.NoError(t, err)
		return event.EventUID
	}
	peers := func(eventUID string) []string {
		t.Helper()
		rows, err := q.QueryContext(ctx, `SELECT p.issue_uid FROM event_link_peers p JOIN events e ON e.id=p.event_id WHERE e.uid=$1`, eventUID)
		require.NoError(t, err)
		defer func() { require.NoError(t, rows.Close()) }()
		labels := []string{}
		for rows.Next() {
			var issueUID string
			require.NoError(t, rows.Scan(&issueUID))
			label := issueUID
			for known, value := range names {
				if value == issueUID {
					label = known
				}
			}
			labels = append(labels, label)
		}
		require.NoError(t, rows.Err())
		sortStrings(labels)
		return labels
	}
	cases := []struct {
		name, kind, related, payload string
		want                         []string
	}{
		{"creation links, outgoing and incoming", "issue.created", "", `{"uid":"<self>","links":[{"type":"blocks","to_issue_uid":"<a>"},{"type":"parent","incoming":true,"to_issue_uid":"<b>"}]}`, []string{"a", "b"}},
		{"snapshot links", "issue.snapshot", "", `{"uid":"<self>","links":[{"type":"related","to_issue_uid":"<a>"}]}`, []string{"a"}},
		{"move snapshot links", "issue.moved", "", `{"issue_uid":"<self>","snapshot":{"uid":"<self>","links":[{"type":"blocks","to_issue_uid":"<a>"}]}}`, []string{"a"}},
		{"link", "issue.linked", "", `{"issue_uid":"<self>","from_uid":"<self>","to_uid":"<a>","type":"blocks"}`, []string{"a", "self"}},
		{"link filed under the far end", "issue.linked", "", `{"issue_uid":"<self>","from_uid":"<a>","to_uid":"<self>","type":"parent"}`, []string{"a", "self"}},
		{"link with issue UID fields", "issue.linked", "", `{"from_issue_uid":"<a>","to_issue_uid":"<b>","type":"related"}`, []string{"a", "b"}},
		{"link naming its peer in the event row", "issue.linked", "c", `{"type":"related"}`, []string{"c"}},
		{"unlink with the stored link's ends", "issue.unlinked", "", `{"from_uid":"<self>","to_uid":"<a>","link_from_uid":"<b>","link_to_uid":"<c>","type":"blocks"}`, []string{"a", "b", "c", "self"}},
		{"link changes", "issue.links_changed", "", `{"issue_uid":"<self>","parent_set_uid":"<a>","parent_removed_uid":"<b>","blocks_added_uids":["<c>"],"blocks_removed_uids":["<d>"],"blocked_by_added_uids":["<e>"],"blocked_by_removed_uids":["<f>"],"related_added_uids":["<g>","<h>"],"related_removed_uids":["<a>"]}`, []string{"a", "b", "c", "d", "e", "f", "g", "h"}},
		{"no links", "issue.created", "", `{"uid":"<self>","links":null}`, []string{}},
		{"malformed links", "issue.created", "", `{"uid":"<self>","links":{"to_issue_uid":["<a>"]},"related_added_uids":"<b>","to_uid":7}`, []string{}},
		{"an event that changes no link", "issue.updated", "c", `{"issue_uid":"<self>","from_uid":"<a>","to_uid":"<b>"}`, []string{}},
	}
	events := map[string]string{}
	for _, c := range cases {
		events[c.name] = insert(c.kind, c.related, c.payload)
		require.Equal(t, c.want, peers(events[c.name]), c.name)
	}
	link := events["link"]
	_, err = q.ExecContext(ctx, `UPDATE events SET payload=$1 WHERE uid=$2`, fill(`{"from_uid":"<d>","to_uid":"<e>","type":"blocks"}`), link)
	require.NoError(t, err)
	require.Equal(t, []string{"d", "e"}, peers(link), "a rewritten payload replaces the names")
	_, err = q.ExecContext(ctx, `UPDATE events SET related_issue_uid=$1 WHERE uid=$2`, name("f"), link)
	require.NoError(t, err)
	require.Equal(t, []string{"d", "e", "f"}, peers(link), "a changed related issue is named")
	_, err = q.ExecContext(ctx, `UPDATE events SET type='issue.updated' WHERE uid=$1`, link)
	require.NoError(t, err)
	require.Empty(t, peers(link), "an event that stops changing links is no longer indexed")
	_, err = q.ExecContext(ctx, `DELETE FROM events WHERE uid=$1`, events["link changes"])
	require.NoError(t, err)
	var left int
	rows, err := q.QueryContext(ctx, `SELECT count(*) FROM event_link_peers p WHERE NOT EXISTS (SELECT 1 FROM events e WHERE e.id=p.event_id)`)
	require.NoError(t, err)
	require.True(t, rows.Next())
	require.NoError(t, rows.Scan(&left))
	require.NoError(t, rows.Close())
	require.Zero(t, left, "a deleted event leaves no names behind")
	return nil
}
