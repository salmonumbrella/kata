package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"go.kenn.io/kata/internal/cron"
)

const (
	// CronOwnerPrefix keys local authority pins by project UID.
	CronOwnerPrefix = "cron_reservation.owner."
	CronReplica     = "replica"
)

var (
	// ErrCronReservationAbsent reports an authoritative lookup miss.
	ErrCronReservationAbsent   = fmt.Errorf("cron reservation: %w", ErrNotFound)
	ErrCronReservationPending  = errors.New("cron reservation authority or current job unavailable")
	ErrCronReservationIdentity = errors.New("run UID already used for a different attempt")
	ErrCronOccurrenceReserved  = errors.New("cron occurrence already reserved")
	ErrCronReservationStale    = errors.New("job definition has changed")
	ErrCronOccurrenceDiscarded = errors.New("occurrence was discarded on resume")
	ErrCronCompareOnly         = errors.New("replica execution policy permits recovery only")
)

// CronReservation is the immutable identity and receipt of a successful attempt.
type CronReservation struct {
	ProjectUID           string    `json:"project_uid"`
	JobUID               string    `json:"job_uid"`
	RunUID               string    `json:"run_uid"`
	DefinitionEventUID   string    `json:"definition_event_uid"`
	OccurrenceKey        string    `json:"occurrence_key"`
	Actor                string    `json:"actor"`
	ExecutorLabel        string    `json:"executor_label,omitempty"`
	AuthorityInstanceUID string    `json:"authority_instance_uid"`
	CreatedAt            time.Time `json:"created_at"`
}

// CronReservationOptions carries the caller grant and local execution policy.
type CronReservationOptions struct {
	Access      CronAccessCheck
	LegacyOwner bool
	CompareOnly bool
}

// CronReservationResult contains a system event only on the original grant.
type CronReservationResult struct {
	Event    *Event          `json:"-"`
	Grant    CronReservation `json:"grant"`
	Replayed bool            `json:"replayed"`
}

// time.Parse alone accepts fractional seconds beyond nanosecond precision,
// silently aliasing distinct attempts. Also reject non-RFC offsets and commas.
var reservationInstant = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}([.][0-9]{1,9})?(Z|[+-]([01][0-9]|2[0-3]):[0-5][0-9])$`)

// CanonicalCronOccurrence normalizes only reservation keys. Observation keys
// remain opaque. Immediate runs have no scheduled instant to discard.
func CanonicalCronOccurrence(key string) (string, time.Time, error) {
	if id, ok := strings.CutPrefix(key, "request:"); ok && cronUID(id) {
		return key, time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339Nano, key)
	t = t.UTC()
	if err != nil || !reservationInstant.MatchString(key) || t.IsZero() || t.Year() < 0 || t.Year() > 9999 {
		return "", time.Time{}, fmt.Errorf("%w: occurrence must be an RFC3339 instant or request:<UID>", cron.ErrInvalid)
	}
	return t.Format(time.RFC3339Nano), t, nil
}

// ValidateCronReservationInput reports field errors before forwarding or comparison.
func ValidateCronReservationInput(job, definition, executor string) error {
	if !cronUID(job) {
		return fmt.Errorf("%w: job_uid must be an uppercase ULID", cron.ErrInvalid)
	}
	if !cronUID(definition) {
		return fmt.Errorf("%w: definition_event_uid must be an uppercase ULID", cron.ErrInvalid)
	}
	if executor != "" && (validateCronRunLabel(executor) != nil || strings.ContainsRune(executor, 0)) {
		return fmt.Errorf("%w: executor_label must be nonblank UTF-8 without NUL, at most 256 bytes", cron.ErrInvalid)
	}
	return nil
}

// ValidateCronReservation checks persisted grants and upstream replies.
func ValidateCronReservation(r CronReservation) error {
	key, _, err := CanonicalCronOccurrence(r.OccurrenceKey)
	if err != nil || key != r.OccurrenceKey {
		return fmt.Errorf("%w: invalid cron reservation", cron.ErrInvalid)
	}
	return validateCronReservationIdentity(r)
}

func validateCronReservationIdentity(r CronReservation) error {
	if err := ValidateCronReservationInput(r.JobUID, r.DefinitionEventUID, r.ExecutorLabel); err != nil {
		return err
	}
	if !cronUID(r.RunUID) || !cronUID(r.ProjectUID) || !cronUID(r.AuthorityInstanceUID) || r.CreatedAt.IsZero() || validateCronRunLabel(r.Actor) != nil || strings.ContainsRune(r.Actor, 0) {
		return fmt.Errorf("%w: invalid cron reservation", cron.ErrInvalid)
	}
	return nil
}

func reservationValue(ctx context.Context, tx Transaction, key string) (string, error) {
	var v string
	err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err == nil && v == "" {
		return "", ErrCronReservationPending
	}
	return v, err
}

const reservationColumns = `run_uid,(SELECT uid FROM projects WHERE id=project_id),job_uid,occurrence_key,definition_event_uid,actor,executor_label,authority_instance_uid,created_at`

func scanReservation(row interface{ Scan(...any) error }) (CronReservation, error) {
	var r CronReservation
	err := row.Scan(&r.RunUID, &r.ProjectUID, &r.JobUID, &r.OccurrenceKey, &r.DefinitionEventUID, &r.Actor, &r.ExecutorLabel, &r.AuthorityInstanceUID, cronTime{&r.CreatedAt})
	if err != nil {
		return CronReservation{}, err
	}
	if ValidateCronReservation(r) != nil {
		return CronReservation{}, ErrCronReservationPending
	}
	return r, nil
}

func insertReservation(ctx context.Context, tx *sql.Tx, r CronReservation) error {
	result, err := tx.ExecContext(ctx, `INSERT INTO cron_reservations(run_uid,project_id,job_uid,occurrence_key,definition_event_uid,actor,executor_label,authority_instance_uid,created_at)
 VALUES ($1,(SELECT id FROM projects WHERE uid=$2),$3,$4,$5,$6,$7,$8,$9) ON CONFLICT(run_uid) DO NOTHING`, r.RunUID, r.ProjectUID, r.JobUID, r.OccurrenceKey, r.DefinitionEventUID, r.Actor, r.ExecutorLabel, r.AuthorityInstanceUID, cronTimeValue(&r.CreatedAt))
	if err != nil {
		return err
	}
	err = requireOneCronRow(result)
	if errors.Is(err, ErrCronConflict) {
		return ErrCronReservationIdentity
	}
	return err
}

func (a CronSQL) reservationRoot(ctx context.Context, tx *sql.Tx, id int64, projectUID string, opts CronReservationOptions) (Project, error) {
	p, err := a.openCronRootProject(ctx, tx, id)
	if errors.Is(err, ErrFederatedSpokeUnsupported) {
		return p, ErrCronReservationPending
	}
	if err != nil {
		return p, err
	}
	if p.UID != projectUID {
		return p, ErrCronReservationPending
	}
	if err := CheckProjectAccessTransaction(ctx, tx, p.UID); err != nil {
		return p, err
	}
	if err := a.checkCronGrant(ctx, tx, p.UID, opts.Access, "observe"); err != nil {
		return p, err
	}
	return p, a.checkReservationOwner(ctx, tx, p, opts.LegacyOwner)
}

// An explicit legacy owner can establish a missing pin only. A replica,
// disabled binding or conflicting root key always takes precedence.
func (a CronSQL) checkReservationOwner(ctx context.Context, tx *sql.Tx, p Project, legacy bool) error {
	var blocked bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM federation_bindings WHERE project_id=$1 AND (enabled=0 OR role<>$2)) OR EXISTS(SELECT 1 FROM federation_root_keys WHERE project_uid=$3 AND active=1 AND authority_uid<>$4)`, p.ID, FederationRoleHub, p.UID, a.InstanceUID).Scan(&blocked); err != nil {
		return err
	}
	owner, err := reservationValue(ctx, tx, CronOwnerPrefix+p.UID)
	if err != nil {
		return err
	}
	if blocked || !cronUID(a.InstanceUID) || (owner != a.InstanceUID && (!legacy || owner != "")) {
		return ErrCronReservationPending
	}
	return nil
}

func (a CronSQL) pinReservationOwner(ctx context.Context, tx *sql.Tx, project string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2) ON CONFLICT(key) DO NOTHING`, CronOwnerPrefix+project, a.InstanceUID)
	return err
}

// Reservation returns an authoritative absence only after proving ownership.
func (a CronSQL) Reservation(ctx context.Context, id int64, projectUID, run string, opts CronReservationOptions) (CronReservation, error) {
	var result CronReservation
	err := a.transactProject(ctx, id, func(tx *sql.Tx) error {
		if _, err := a.reservationRoot(ctx, tx, id, projectUID, opts); err != nil {
			return err
		}
		r, err := scanReservation(tx.QueryRowContext(ctx, `SELECT `+reservationColumns+` FROM cron_reservations WHERE run_uid=$1 AND project_id=$2`, run, id))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrCronReservationAbsent
		}
		if err != nil {
			return err
		}
		if r.AuthorityInstanceUID != a.InstanceUID {
			return ErrCronReservationPending
		}
		result = r
		return nil
	})
	return result, err
}

// ReserveOccurrence serializes the decision with lifecycle changes. A conflict
// on the global run index can still race another project at insert time.
func (a CronSQL) ReserveOccurrence(ctx context.Context, id int64, in CronReservation, opts CronReservationOptions) (CronReservationResult, error) {
	var out CronReservationResult
	key, due, err := CanonicalCronOccurrence(in.OccurrenceKey)
	if err != nil {
		return out, err
	}
	in.OccurrenceKey = key
	in.AuthorityInstanceUID = a.InstanceUID
	err = a.transactProject(ctx, id, func(tx *sql.Tx) error {
		out = CronReservationResult{}
		p, err := a.reservationRoot(ctx, tx, id, in.ProjectUID, opts)
		if err != nil {
			return err
		}
		r := in
		r.Actor, err = a.effectiveMutationActor(ctx, tx, id, in.Actor)
		if err != nil {
			return err
		}
		r.CreatedAt = time.Now().UTC()
		if err := validateCronReservationIdentity(r); err != nil {
			return err
		}
		retained, err := scanReservation(tx.QueryRowContext(ctx, `SELECT `+reservationColumns+` FROM cron_reservations WHERE run_uid=$1`, r.RunUID))
		if err == nil {
			r.CreatedAt = retained.CreatedAt
			if retained != r {
				return ErrCronReservationIdentity
			}
			out = CronReservationResult{Grant: retained, Replayed: true}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		winner, err := scanReservation(tx.QueryRowContext(ctx, `SELECT `+reservationColumns+` FROM cron_reservations WHERE project_id=$1 AND job_uid=$2 AND occurrence_key=$3`, id, r.JobUID, r.OccurrenceKey))
		if err == nil {
			if winner.AuthorityInstanceUID != a.InstanceUID {
				return ErrCronReservationPending
			}
			out.Grant = winner
			return ErrCronOccurrenceReserved
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if opts.CompareOnly {
			return ErrCronCompareOnly
		}
		var used bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM cron_runs WHERE uid=$1)`, r.RunUID).Scan(&used); err != nil {
			return err
		}
		if used {
			return ErrCronReservationIdentity
		}
		job, err := availableCronJob(ctx, tx, p, r.JobUID, false)
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrCronRequestUnavailable) {
			return ErrCronReservationPending
		}
		if err != nil {
			return err
		}
		if job.DefinitionEventUID != r.DefinitionEventUID {
			return ErrCronReservationStale
		}
		if cutoff := CronPassoverFromMetadata(p.Metadata, r.JobUID); cutoff != nil {
			if cutoff.Invalid {
				return ErrCronReservationPending
			}
			if !due.IsZero() && !due.After(cutoff.Through) {
				return ErrCronOccurrenceDiscarded
			}
		}
		if err := insertReservation(ctx, tx, r); err != nil {
			return err
		}
		if opts.LegacyOwner {
			if err := a.pinReservationOwner(ctx, tx, p.UID); err != nil {
				return err
			}
		}
		event, err := a.Audit(ctx, tx, "project.cron_occurrence_reserved", r.Actor, r)
		if err != nil {
			return err
		}
		out.Event = &event
		out.Grant = r
		return nil
	})
	return out, err
}

// AdmitReservationForward checks caller fences and the project grant without
// holding a transaction while waiting for a parent.
func (a CronSQL) AdmitReservationForward(ctx context.Context, id int64, projectUID string, access CronAccessCheck) error {
	return a.transactProject(ctx, id, func(tx *sql.Tx) error {
		if err := lockUnfencedCronProject(ctx, tx, id); err != nil {
			return err
		}
		var valid bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM projects p JOIN federation_bindings b ON p.id=b.project_id WHERE p.id=$1 AND p.uid=$2 AND p.deleted_at IS NULL AND b.enabled=1 AND b.role=$3 AND b.hub_project_uid=$2)`, id, projectUID, FederationRoleSpoke).Scan(&valid); err != nil {
			return err
		}
		if !valid {
			return ErrCronReservationPending
		}
		if err := CheckProjectAccessTransaction(ctx, tx, projectUID); err != nil {
			return err
		}
		return a.checkCronGrant(ctx, tx, projectUID, access, "observe")
	})
}
