package db

import (
	"context"
	"database/sql"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ReadReadySnapshot reads both lease partitions at one instant in one
// snapshot. Each partition retains the backend's indexed ready ordering.
func ReadReadySnapshot[T any](ctx context.Context, begin func(context.Context, *sql.TxOptions) (*sql.Tx, error), isolation sql.IsolationLevel, limit int, filter ReadyIssuesFilter, read func(context.Context, *sql.Tx, int, ReadyIssuesFilter) ([]T, error)) ([]T, error) {
	tx, err := begin(ctx, &sql.TxOptions{ReadOnly: true, Isolation: isolation})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if filter.At.IsZero() {
		filter.At = time.Now()
	}
	filter.Denials = slices.DeleteFunc(slices.Clone(filter.Denials), func(d ReadyDenial) bool { return !d.Until.After(filter.At) })
	filter.KnownLease = new(false)
	rows, err := read(ctx, tx, limit, filter)
	if err != nil {
		return nil, err
	}
	if limit <= 0 || len(rows) < limit {
		remaining := 0
		if limit > 0 {
			remaining = limit - len(rows)
		}
		filter.KnownLease = new(true)
		leased, err := read(ctx, tx, remaining, filter)
		if err != nil {
			return nil, err
		}
		rows = append(rows, leased...)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return rows, nil
}

// ReadySelect adds the matched refusal order to the scheduled issue projection.
// The join and the projected value must use the same binding snapshot.
func ReadySelect(columns, join, issueSource string) string {
	order := "0"
	if join != "" {
		order = "COALESCE(refused.pos, 0)"
	}
	return `SELECT ` + columns + `, schedule_recurrence.timezone, ` + order + `
		FROM ` + issueSource + `
		JOIN projects p ON p.id = i.project_id
		LEFT JOIN recurrences schedule_recurrence ON schedule_recurrence.id = i.recurrence_id` + join
}

// ReadyRow lets the existing scheduled issue scanners read the extra ready column.
type ReadyRow struct {
	Rows         *sql.Rows
	RefusalOrder int64
}

func (r *ReadyRow) Scan(dest ...any) error {
	return r.Rows.Scan(append(dest, &r.RefusalOrder)...)
}

// ReadyDenialJoin matches observations against the current binding in
// the same transaction as the ready rows.
func (f ReadyIssuesFilter) ReadyDenialJoin(args *[]any, postgres bool) string {
	if f.KnownLease == nil || len(f.Denials) == 0 {
		return ""
	}
	add := func(v any) string {
		*args = append(*args, v)
		if postgres {
			return "$" + strconv.Itoa(len(*args))
		}
		return "?"
	}
	number := func(v int64) string {
		return "CAST(" + add(v) + " AS BIGINT)"
	}

	var q strings.Builder
	q.WriteString(` LEFT JOIN (
		WITH d(pid, puid, uid, url, hid, huid, actor, insecure, created, relay, pos)
		AS (VALUES `)
	for i, d := range f.Denials {
		if i > 0 {
			q.WriteByte(',')
		}
		var insecure int64
		if d.AllowInsecure {
			insecure = 1
		}
		q.WriteString("(" + strings.Join([]string{
			number(d.ProjectID), add(d.ProjectUID), add(d.IssueUID),
			add(d.HubURL), number(d.HubProjectID), add(d.HubProjectUID),
			add(d.Actor), number(insecure),
			add(d.CreatedAt.UTC().Format("2006-01-02T15:04:05.000Z")),
			add(d.RelayConfig), number(d.Order),
		}, ",") + ")")
	}
	q.WriteString(`)
		SELECT d.pid, d.puid, d.uid, d.pos
		FROM d JOIN federation_bindings b ON b.project_id = d.pid
		WHERE b.role = 'spoke' AND b.enabled = 1 AND b.push_enabled = 1
		  AND b.relay_config IS NOT DISTINCT FROM NULLIF(d.relay, '')
		  AND b.hub_url = d.url
		  AND b.hub_project_id = d.hid AND b.hub_project_uid = d.huid
		  AND b.bound_actor = d.actor AND b.allow_insecure = d.insecure
		  AND b.created_at = d.created
	) refused ON refused.pid = i.project_id
	          AND refused.puid = p.uid AND refused.uid = i.uid `)
	return q.String()
}

// AppendReadyOrder keeps ordinary ready ordering except that a repeated
// refusal goes behind older refusals when marked work is all that remains.
func (f ReadyIssuesFilter) AppendReadyOrder(q *strings.Builder) {
	q.WriteString(" ORDER BY ")
	if f.KnownLease != nil && *f.KnownLease && len(f.Denials) > 0 {
		q.WriteString("COALESCE(refused.pos, 0), ")
	}
	if f.PriorityFirst {
		q.WriteString("COALESCE(i.priority, 5), ")
	}
	q.WriteString("i.updated_at DESC, i.id DESC")
}
