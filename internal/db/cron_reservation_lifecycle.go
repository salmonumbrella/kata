package db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// ProjectUIDSource distinguishes local creation, host provisioning and enrollment.
type ProjectUIDSource uint8

// Only a locally minted UID establishes ownership without explicit configuration.
const (
	ReplicaProjectUID ProjectUIDSource = iota
	HostProjectUID
	LocalProjectUID
)

// InitCronOwner records project provenance in the creation transaction. Leave
// a host UID unmarked until a matching configured owner grants a reservation.
func InitCronOwner(ctx context.Context, tx Transaction, project, instance string, source ProjectUIDSource) error {
	if source == HostProjectUID {
		return nil
	}
	owner := CronReplica
	if source == LocalProjectUID {
		owner = instance
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2)`, CronOwnerPrefix+project, owner)
	return err
}

// MarkCronReplica is called under the project lock, including on legacy leave.
// Replacing an owner pin is safe only before the first reservation.
func MarkCronReplica(ctx context.Context, tx Transaction, id int64, target string) error {
	var source string
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, id).Scan(&source); err != nil {
		return err
	}
	if target == "" {
		target = source
	}
	retained, err := hasReservations(ctx, tx, id)
	if err != nil {
		return err
	}
	if retained {
		return fmt.Errorf("%w: cannot transfer retained cron reservations", ErrFederatedSpokeUnsupported)
	}
	if source != target {
		if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, CronOwnerPrefix+source); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, CronOwnerPrefix+target, CronReplica)
	return err
}

func hasReservations(ctx context.Context, tx Transaction, id int64) (bool, error) {
	var retained bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM cron_reservations WHERE project_id=$1)`, id).Scan(&retained)
	return retained, err
}

func (a CronSQL) mergeReservationOwners(ctx context.Context, tx *sql.Tx, source, target Project, configured func(string, string) bool) error {
	retained, err := hasReservations(ctx, tx, source.ID)
	if err != nil {
		return err
	}
	if retained {
		legacy := configured != nil && configured(target.UID, a.InstanceUID)
		if err := a.checkReservationOwner(ctx, tx, target, legacy); err != nil {
			return err
		}
		if legacy {
			if err := a.pinReservationOwner(ctx, tx, target.UID); err != nil {
				return err
			}
		}
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, CronOwnerPrefix+source.UID)
	return err
}

// Validate project ownership and both uniqueness constraints before replacement.
func validateReservationBackup(records []ImportRecord) error {
	projects := map[string]int64{}
	spokes := map[int64]bool{}
	authorities := map[string]string{}
	jobs := map[string]int64{}
	meta := map[string]string{}
	var instance string
	for _, record := range records {
		switch r := record.(type) {
		case *ProjectExport:
			projects[r.UID] = r.ID
		case *CronJobExport:
			jobs[r.UID] = r.ProjectID
		case *FederationBindingExport:
			if r.Role == string(FederationRoleSpoke) {
				spokes[r.ProjectID] = true
			}
		case *RootKeyPin:
			if !r.Retired {
				authorities[r.ProjectUID] = r.AuthorityUID
			}
		case *MetaKV:
			if r.Key == "instance_uid" {
				instance = r.Value
			}
			if strings.HasPrefix(r.Key, CronOwnerPrefix) {
				if _, ok := meta[r.Key]; ok {
					return fmt.Errorf("duplicate cron reservation metadata %q", r.Key)
				}
				meta[r.Key] = r.Value
			}
		}
	}
	for key, value := range meta {
		project := strings.TrimPrefix(key, CronOwnerPrefix)
		id, exists := projects[project]
		authority := authorities[project]
		if !exists || (value != CronReplica && (!cronUID(project) || value != instance || !cronUID(value) || spokes[id] || authority != "" && authority != value)) {
			return fmt.Errorf("invalid cron reservation owner for %q", project)
		}
	}
	attempts := map[string]bool{}
	winners := map[[3]string]bool{}
	for _, record := range records {
		r, ok := record.(*CronReservationExport)
		if !ok {
			continue
		}
		key := [3]string{r.ProjectUID, r.JobUID, r.OccurrenceKey}
		if attempts[r.RunUID] || winners[key] || meta[CronOwnerPrefix+r.ProjectUID] != r.AuthorityInstanceUID {
			return fmt.Errorf("duplicate or unowned cron reservation %q", r.RunUID)
		}
		if id, ok := jobs[r.JobUID]; ok && id != projects[r.ProjectUID] {
			return fmt.Errorf("wrong project for cron reservation %q", r.RunUID)
		}
		attempts[r.RunUID] = true
		winners[key] = true
	}
	return nil
}

// CronCopyRecords runs after merge remapping. Never inherit a root identity
// through a copy, including a stream written before ownership pins existed.
func CronCopyRecords(records []ImportRecord) []ImportRecord {
	out := make([]ImportRecord, 0, len(records))
	for _, r := range records {
		if _, ok := r.(*CronReservationExport); ok {
			continue
		}
		if m, ok := r.(*MetaKV); ok && strings.HasPrefix(m.Key, CronOwnerPrefix) {
			continue
		}
		if p, ok := r.(*ProjectExport); ok && p.UID != SystemProjectUID {
			out = append(out, &MetaKV{Key: CronOwnerPrefix + p.UID, Value: CronReplica})
		}
		out = append(out, r)
	}
	return out
}
