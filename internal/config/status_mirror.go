package config

import (
	"fmt"
	"strings"
)

// StatusMirror names exact binding keys within one project.
type StatusMirror struct {
	Project      string   `toml:"project"`
	Source       string   `toml:"source"`
	Destinations []string `toml:"destinations"`
}

func validateStatusMirrors(routes []StatusMirror) error {
	seen := make(map[[2]string]bool)
	for i, route := range routes {
		if strings.TrimSpace(route.Project) == "" || len(route.Destinations) == 0 {
			return fmt.Errorf("status_mirror[%d] requires a project and at least one destination", i)
		}
		pair := [2]string{route.Project, route.Source}
		if seen[pair] {
			return fmt.Errorf("status_mirror[%d] repeats a project and source", i)
		}
		seen[pair] = true
		keys := make(map[string]bool)
		for _, key := range append([]string{route.Source}, route.Destinations...) {
			provider, id, _ := strings.Cut(key, ":")
			switch provider {
			case "github", "linear", "notion", "plane", "ticktick", "todoist", "twenty":
			default:
				return fmt.Errorf("status_mirror[%d] requires a provider that supports publishing and two-way status", i)
			}
			if keys[key] || strings.TrimSpace(id) == "" || strings.TrimSpace(key) != key {
				return fmt.Errorf("status_mirror[%d] requires distinct, complete source keys", i)
			}
			keys[key] = true
		}
	}
	return nil
}
