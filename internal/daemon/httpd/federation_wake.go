package httpd

import (
	"context"

	"go.kenn.io/kata/internal/db"
)

// SubscribeFederationWakes subscribes to broadcaster now and returns the loop
// that wakes the federation runner for every broadcast event store wrote
// itself, until ctx ends. Subscribing before the runner starts means no local
// write after this call goes unnoticed.
//
// Each wake names the event's project, so the runner syncs only that
// project's spoke binding. A move wakes every spoke: the destination push can
// depend on the moved issue's earlier events in any project the issue passed
// through, and those bindings may still owe the hub those events. An event
// without a project also wakes every spoke. Events the runner pulled from a hub
// are broadcast too, for clients and hooks, but they are the runner's own
// work and must not schedule another pass; pushes accepted from downstream
// relays wake the runner from their handler.
//
// When the subscription overflows, the broadcaster drops it and the events it
// missed are unknown. The loop subscribes again and then wakes every spoke:
// that pass covers every write the old subscription missed, and the new
// subscription sees every write after it.
func SubscribeFederationWakes(
	broadcaster *EventBroadcaster,
	store db.Storage,
	wakeProject func(projectID int64),
	wakeAll func(),
) func(ctx context.Context) {
	localInstanceUID := store.InstanceUID()
	return broadcaster.subscribeEventWakes(func(msg StreamMsg) {
		if msg.Event == nil || msg.Event.OriginInstanceUID != localInstanceUID {
			return
		}
		if msg.Event.ProjectID == 0 || msg.movedFromProjectUID != "" {
			wakeAll()
			return
		}
		wakeProject(msg.Event.ProjectID)
	}, wakeAll)
}
