package web

import (
	"context"
	"net/http"
	"time"

	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/alexandria/caldav"
)

// deleterSlack is how far the record of a deletion may sit from the time the
// task or event says it was last changed and still be the same deletion. The
// record is written just after the app is answered.
const deleterSlack = 10 * time.Second

// deletedBy names the app that deleted each of these over CalDAV, by id. The
// times are when each was last changed: something an app deleted that was
// then restored and deleted again in the browser is not the app's deletion.
// A nameless app is "".
func (d Deps) deletedBy(ctx context.Context, list string, changed map[string]time.Time) (map[string]caldav.Change, error) {
	ids := make([]string, 0, len(changed))
	for id := range changed {
		ids = append(ids, id)
	}
	found, err := caldav.Deleters(ctx, d.DB, list, ids)
	if err != nil {
		return nil, err
	}
	for id, c := range found {
		if gap := c.At.Sub(changed[id]); gap < -deleterSlack || gap > deleterSlack {
			delete(found, id)
		}
	}
	return found, nil
}

// davChanges lists the latest writes apps made over CalDAV, newest first.
func (d Deps) davChanges(ctx context.Context, limit int) ([]caldav.Change, error) {
	return caldav.Changes(ctx, d.DB, limit)
}

// davAction says what a recorded CalDAV write did, as a message to translate.
func davAction(c caldav.Change) string {
	ok, event := c.Status >= 200 && c.Status < 300, c.List == "events"
	pick := func(task, ev string) string {
		if event {
			return ev
		}
		return task
	}
	switch {
	case c.Blocked:
		return pick("Was stopped from deleting a task", "Was stopped from deleting an event")
	case c.Method == http.MethodDelete && c.ObjectID == "":
		return "Tried to delete the whole list"
	case c.Method == "MKCALENDAR" || c.Method == "MKCOL":
		return "Tried to add a list"
	case !ok:
		return "Was refused a change"
	case c.Method == http.MethodDelete:
		return pick("Deleted a task", "Deleted an event")
	case c.Method == http.MethodPut && c.Status == http.StatusCreated:
		return pick("Added a task", "Added an event")
	case c.Method == http.MethodPut:
		return pick("Changed a task", "Changed an event")
	}
	return "Made a change"
}
