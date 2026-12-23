package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"go.kenn.io/kata/internal/cron"
)

const reservationPrefix = "cron_reservation."

// CronReservationCopyPrefix plus a job UID is the meta key marking a copied job,
// which keeps its existing reservations but cannot grant new ones.
const CronReservationCopyPrefix = "cron_reservation_copy."

// ErrCronReservationPending reports that this store cannot grant or rule out a
// reservation. Callers must not launch the run.
var ErrCronReservationPending = errors.New("cron reservation authority unavailable")

// ErrCronReservationAbsent reports a lookup in the granting store that found no
// reservation for the occurrence.
var ErrCronReservationAbsent = errors.New("cron reservation absent")

// CronReservationParams identifies a job occurrence and the run claiming it.
// Lookups ignore RunUID and Actor.
type CronReservationParams struct {
	ProjectID                            int64
	JobUID, OccurrenceKey, RunUID, Actor string
	Access                               CronAccessCheck
}

// CronWinner records the run that holds an occurrence, who reserved it, and when.
type CronWinner struct {
	RunUID     string    `json:"run_uid"`
	Actor      string    `json:"actor"`
	ReservedAt time.Time `json:"reserved_at"`
}

// CronReservationResult reports who holds an occurrence. Conflict means another
// run holds it, Replayed means this run already did, and Event is set only on a
// new grant.
type CronReservationResult struct {
	JobUID        string     `json:"job_uid"`
	OccurrenceKey string     `json:"occurrence_key"`
	Winner        CronWinner `json:"winner"`
	Replayed      bool       `json:"replayed"`
	Conflict      bool       `json:"-"`
	Event         *Event     `json:"-"`
}

// Valid reports whether w has a well-formed run UID, an actor, and a reservation time.
func (w CronWinner) Valid() bool {
	return validReservationAttempt(w.RunUID, w.Actor) && !w.ReservedAt.IsZero()
}

func validReservationAttempt(run, actor string) bool {
	return cronUID(run) && strings.TrimSpace(actor) != "" && len(actor) <= 256 && utf8.ValidString(actor)
}

var errInvalidOccurrenceKey = fmt.Errorf("%w: invalid occurrence key, use an RFC3339 instant with at most 9 fractional digits or request:<uppercase ULID>", cron.ErrInvalid)

func canonicalOccurrence(key string) (string, error) {
	if id, ok := strings.CutPrefix(key, "request:"); ok && cronUID(id) {
		return key, nil
	}
	t, err := time.Parse(time.RFC3339Nano, key)
	// Parse accepts truncated fractions and non-RFC offsets. Never alias those to a grant.
	_, offset := t.Zone()
	if err != nil || len(key) < 20 || key[13] != ':' || strings.Contains(key, ",") || offset <= -86400 || offset >= 86400 || t.UTC().Year() < 0 || t.UTC().Year() > 9999 {
		return "", errInvalidOccurrenceKey
	}
	if key[19] == '.' && strings.IndexAny(key[20:], "Z+-") > 9 {
		return "", errInvalidOccurrenceKey
	}
	if !strings.HasSuffix(key, "Z") && key[len(key)-2] > '5' {
		return "", errInvalidOccurrenceKey
	}
	return t.UTC().Format(time.RFC3339Nano), nil
}

// Normalize checks the attempt before forwarding or storing it.
func (p *CronReservationParams) Normalize(write bool) error {
	if !cronUID(p.JobUID) || write && !validReservationAttempt(p.RunUID, p.Actor) {
		return cron.ErrInvalid
	}
	key, err := canonicalOccurrence(p.OccurrenceKey)
	p.OccurrenceKey = key
	return err
}

func validateReservationMeta(m *MetaKV) error {
	if id, ok := strings.CutPrefix(m.Key, CronReservationCopyPrefix); ok && (!cronUID(id) || m.Value != "1") {
		return cron.ErrInvalid
	}
	if suffix, ok := strings.CutPrefix(m.Key, reservationPrefix); ok {
		job, raw, _ := strings.Cut(suffix, ".")
		key, err := canonicalOccurrence(raw)
		var w CronWinner
		if err != nil || key != raw || !cronUID(job) || json.Unmarshal([]byte(m.Value), &w) != nil || !w.Valid() {
			return cron.ErrInvalid
		}
	}
	return nil
}

// Detached replicas and imported copies must never elect themselves.
func reservationOwner(ctx context.Context, tx *sql.Tx, p Project) (bool, error) {
	var owner bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (
 SELECT 1 FROM meta m WHERE m.key='instance_uid'
 AND (m.value=(SELECT origin_instance_uid FROM events WHERE project_id=$1 ORDER BY id LIMIT 1)
      OR EXISTS (SELECT 1 FROM events WHERE origin_instance_uid=m.value AND project_id=$1 AND type='project.created'))
 AND NOT EXISTS (SELECT 1 FROM meta WHERE key=$2)
 AND NOT EXISTS (SELECT 1 FROM federation_root_keys WHERE project_uid=$3 AND active=1 AND authority_uid<>m.value))`, p.ID, FederationHeldCursorPrefix+p.UID, p.UID).Scan(&owner)
	return owner, err
}

// Deleted and disabled jobs, paused projects and discarded instants get no new grant.
func reservationBlocked(job CronJob, metadata JSONBlob, key string) bool {
	if job.DeletedAt != nil || !job.Definition.Enabled || CronProjectPauseFromMetadata(metadata) != nil {
		return true
	}
	c := CronPassoverFromMetadata(metadata, job.UID)
	if c == nil {
		return false
	}
	at, err := time.Parse(time.RFC3339Nano, key)
	return c.Invalid || err == nil && !at.After(c.Through)
}

// Reservation serializes lookup and first grant with job edits and project moves.
func (a CronSQL) Reservation(ctx context.Context, in CronReservationParams, write bool) (CronReservationResult, error) {
	var out CronReservationResult
	if err := in.Normalize(write); err != nil {
		return out, err
	}
	out.JobUID, out.OccurrenceKey = in.JobUID, in.OccurrenceKey
	err := a.transactProject(ctx, in.ProjectID, func(tx *sql.Tx) error {
		p, err := a.openCronRootProject(ctx, tx, in.ProjectID)
		if err != nil {
			return err
		}
		if err = a.checkCronGrant(ctx, tx, p.UID, in.Access, "observe"); err != nil {
			return err
		}
		var copied bool
		row, err := scanCron(tx.QueryRowContext(ctx, "SELECT "+cronDefinitionColumns+", EXISTS(SELECT 1 FROM meta WHERE key=$3) FROM cron_jobs WHERE project_id=$1 AND uid=$2", p.ID, in.JobUID, CronReservationCopyPrefix+in.JobUID), &copied)
		if err != nil {
			return err
		}
		key := reservationPrefix + in.JobUID + "." + in.OccurrenceKey
		var raw string
		err = tx.QueryRowContext(ctx, "SELECT value FROM meta WHERE key=$1", key).Scan(&raw)
		if err == nil {
			if json.Unmarshal([]byte(raw), &out.Winner) != nil || !out.Winner.Valid() {
				return ErrCronReservationPending
			}
			out.Conflict = write && out.Winner.RunUID != in.RunUID
			out.Replayed = write && !out.Conflict
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if copied {
			return ErrCronReservationPending
		}
		owner, err := reservationOwner(ctx, tx, p)
		if err != nil {
			return err
		}
		if !owner {
			return ErrCronReservationPending
		}
		if !write {
			return ErrCronReservationAbsent
		}
		job, err := jobFromRow(row)
		if err != nil {
			return err
		}
		if reservationBlocked(job, p.Metadata, in.OccurrenceKey) {
			return ErrCronReservationPending
		}
		out.Winner = CronWinner{in.RunUID, in.Actor, time.Now().UTC()}
		value, err := json.Marshal(out.Winner)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO meta(key,value) VALUES($1,$2)", key, string(value)); err != nil {
			return err
		}
		payload, err := json.Marshal(out)
		if err != nil {
			return err
		}
		event, err := a.InsertEvent(ctx, tx, CronEvent{ProjectID: p.ID, ProjectUID: p.UID, ProjectName: p.Name, Actor: in.Actor, Type: "project.cron_occurrence_reserved", Payload: string(payload)})
		out.Event = &event
		return err
	})
	return out, err
}
