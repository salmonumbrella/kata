package db

import (
	"bytes"
	"database/sql"
	"encoding/json/v2"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
)

func TestFederationLinkScope(t *testing.T) {
	group := make([]int64, 5000)
	for i := range group {
		group[i] = int64(i + 1)
	}
	scope := federationLinkScope(group)
	slices.Reverse(group)
	if len(scope) > 64 || scope != federationLinkScope(group) || scope == federationLinkScope(group[1:]) {
		t.Fatal("scope must be bounded, order independent and sensitive to membership")
	}
	if group[0] != 5000 {
		t.Fatal("scope changed caller's project order")
	}
}

func TestFederationLinkShadowMismatch(t *testing.T) {
	var out bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&out, nil))
	event := linkOperationEvent("e", "issue.linked", "a", `{"type":"blocks","from_uid":"a","to_uid":"b"}`)
	ref := FoldEvents([]FoldEvent{event}).Links
	replay := maps.Clone(ref)
	checkedLinkReplay(t.Context(), logger, ref, replay)
	if out.Len() != 0 {
		t.Fatal("matching replay triggered warning")
	}
	clear(replay)
	got := checkedLinkReplay(t.Context(), logger, ref, replay)
	if !maps.Equal(got, ref) || len(got) != 1 || !strings.Contains(out.String(), "level=WARN") {
		t.Fatalf("expected warning and reference fallback, got %v and %q", got, out.String())
	}
}

func TestFederationLinkShadowMixedRelay(t *testing.T) {
	ctx := t.Context()
	pool, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	event := linkOperationEvent("e", "issue.snapshot", "a", `{"links":[{"type":"blocks","to_issue_uid":"hidden"},{"type":"blocks","to_issue_uid":"b"}]}`)
	filtered, keep, err := StripCrossProjectLinkAdditions(event, func(uid string) bool { return uid == "hidden" })
	if err != nil || !keep {
		t.Fatalf("filter snapshot: keep=%v err=%v", keep, err)
	}
	raw, err := json.Marshal(FederationLinkOperations(event))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `CREATE TABLE events(uid TEXT, payload TEXT);
CREATE TABLE federation_link_operations(event_uid TEXT, operations TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO events VALUES('e',?)`, string(event.Payload)); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO federation_link_operations VALUES('e',?)`, string(raw)); err != nil {
		t.Fatal(err)
	}
	for _, corrupt := range []bool{false, true} {
		if corrupt {
			if _, err := tx.ExecContext(ctx, `UPDATE federation_link_operations SET operations='[]'`); err != nil {
				t.Fatal(err)
			}
		}
		_, shadow, err := PrepareFederationLinkShadow(ctx, tx, []FoldEvent{filtered})
		if err != nil {
			t.Fatal(err)
		}
		if _, repair := shadow.backfill[event.UID]; repair != corrupt {
			t.Fatalf("backfill=%v for corrupt=%v", repair, corrupt)
		}
		if len(shadow.links) != 1 || !shadow.links[FoldLinkKey{"a", "b", "blocks"}].Present {
			t.Fatalf("expected only allowed link, got %v", shadow.links)
		}
	}
}
