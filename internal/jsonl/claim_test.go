package jsonl_test

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/jsonl"
)

func TestRoundtripClaimWithChildren(t *testing.T) {
	ctx := t.Context()
	src := openExportTestDB(t)
	p, err := src.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	root, _, err := src.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "epic", Author: "tester"})
	require.NoError(t, err)
	_, _, err = src.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "child", Author: "tester", Links: []db.InitialLink{{Type: "parent", ToNumber: root.ID}}})
	require.NoError(t, err)
	session := strings.Repeat("a", 64)
	_, err = src.ClaimOwner(ctx, db.ClaimOwnerParams{IssueID: root.ID, Actor: "tester", Session: session, TTL: time.Hour, WithChildren: true})
	require.NoError(t, err)
	var buf bytes.Buffer
	require.NoError(t, jsonl.Export(ctx, src, &buf, jsonl.ExportOptions{}))
	dst := openExportTestDB(t)
	require.NoError(t, jsonl.Import(ctx, &buf, dst))
	for caller, want := range map[string]int{"": 0, session: 1} {
		issues, err := dst.ReadyIssuesGlobal(ctx, 0, db.ReadyIssuesFilter{Unowned: true, ClaimSession: caller})
		require.NoError(t, err)
		require.Len(t, issues, want)
	}
}
