package config

import (
	"fmt"
	"strings"

	"go.kenn.io/kata/internal/uid"
)

// CronExecuteMode controls which replica definitions a local adapter may execute.
type CronExecuteMode string

const (
	// ModeNone excludes all replica jobs and workflows.
	ModeNone CronExecuteMode = "none"
	// ModeOwned requires the member actor to be the stored creator.
	ModeOwned CronExecuteMode = "owned"
	// ModeAll allows all replica jobs and workflows.
	ModeAll CronExecuteMode = "all"
)

func validExecuteMode(value string) bool {
	switch CronExecuteMode(value) {
	case ModeNone, ModeOwned, ModeAll:
		return true
	default:
		return false
	}
}

// CronReservationOwner is an explicit opt-in for a legacy, unmarked project.
type CronReservationOwner struct {
	ProjectUID  string `toml:"project_uid"`
	InstanceUID string `toml:"instance_uid"`
}

// CronConfig is local execution policy, never replicated with definitions.
type CronConfig struct {
	ReservationOwners []CronReservationOwner `toml:"reservation_owner"`
	ReplicaExecute    string                 `toml:"replica_execute"`
	Projects          []CronProjectConfig    `toml:"project"`
}

// CronProjectConfig overrides execution policy for the current local name.
type CronProjectConfig struct {
	Name    string `toml:"name"`
	Execute string `toml:"execute"`
}

func trimCronConfig(cfg *CronConfig) {
	cfg.ReplicaExecute = strings.TrimSpace(cfg.ReplicaExecute)
	for i := range cfg.Projects {
		cfg.Projects[i].Execute = strings.TrimSpace(cfg.Projects[i].Execute)
	}
}

// Validate checks local policy without accessing storage. An absent global
// mode selects the replica default of none; a project override needs a mode.
func (cfg CronConfig) Validate() error {
	if cfg.ReplicaExecute != "" && !validExecuteMode(cfg.ReplicaExecute) {
		return fmt.Errorf("cron.replica_execute must be none, owned or all")
	}
	owners := map[string]bool{}
	for _, o := range cfg.ReservationOwners {
		if !uid.Valid(o.ProjectUID) || !uid.Valid(o.InstanceUID) || o.ProjectUID != strings.ToUpper(o.ProjectUID) || o.InstanceUID != strings.ToUpper(o.InstanceUID) || owners[o.ProjectUID] {
			return fmt.Errorf("cron.reservation_owner requires uppercase ULIDs for project_uid and instance_uid and a unique project_uid")
		}
		owners[o.ProjectUID] = true
	}
	seen := make(map[string]bool, len(cfg.Projects))
	for i, project := range cfg.Projects {
		if err := ValidateProjectName(project.Name); err != nil {
			return fmt.Errorf("cron.project[%d].name: %w", i, err)
		}
		if seen[project.Name] {
			return fmt.Errorf("cron.project[%d]: duplicate name %q", i, project.Name)
		}
		seen[project.Name] = true
		if !validExecuteMode(project.Execute) {
			return fmt.Errorf("cron.project[%d].execute must be none, owned or all", i)
		}
	}
	return nil
}

// ReservationOwner matches a configured legacy project and daemon pair.
func (cfg CronConfig) ReservationOwner(project, instance string) bool {
	for _, owner := range cfg.ReservationOwners {
		if owner.ProjectUID == project && owner.InstanceUID == instance {
			return true
		}
	}
	return false
}
