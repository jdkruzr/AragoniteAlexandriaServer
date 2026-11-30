package web

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"time"

	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/alexandria/caldav"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/alexandria/i18n"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/alexandria/settings"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/alexandria/taskdb"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/alexandria/taskstore"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/alexandria/tasksvc"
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

// stoppedApp is an app the wipe brake refused, on Today for the owner to
// decide about.
type stoppedApp struct {
	Client  string // as recorded; "" when the app gave no name
	Name    string // to show
	Refused int
	Deleted int // tasks it deleted in the last day that are still in Deleted Tasks
}

// appRule is one of the owner's standing decisions, in Settings.
type appRule struct {
	Client, Name string
	Blocked      bool
	Until        time.Time // when "let it" ends; zero when blocked
}

func (d Deps) appRules(ctx context.Context) (caldav.AppRules, error) {
	stored, err := settings.Get(ctx, d.DB, settings.CalDAVAppRules, "")
	return caldav.ParseAppRules(stored), err
}

func appLabel(l i18n.Localizer, client string) string {
	if client == "" {
		return l.T("An app")
	}
	return client
}

// appDeletions are the tasks in the trash that the app deleted in the last day.
func (d Deps) appDeletions(ctx context.Context, client string, all []tasksvc.Task, now time.Time) ([]string, error) {
	changed := map[string]time.Time{}
	for _, t := range all {
		if t.Deleted && now.Sub(t.UpdatedAt) < 24*time.Hour {
			changed[t.ID] = t.UpdatedAt
		}
	}
	by, err := d.deletedBy(ctx, "tasks", changed)
	if err != nil {
		return nil, err
	}
	var ids []string
	for id, c := range by {
		if c.Client == client {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids, nil
}

// stoppedApps lists the apps waiting on the owner, with what each deleted.
func (d Deps) stoppedApps(ctx context.Context, l i18n.Localizer, all []tasksvc.Task, now time.Time) ([]stoppedApp, error) {
	rules, err := d.appRules(ctx)
	if err != nil {
		return nil, err
	}
	found, err := caldav.StoppedApps(ctx, d.DB, rules, now)
	if err != nil || len(found) == 0 {
		return nil, err
	}
	out := make([]stoppedApp, 0, len(found))
	for _, a := range found {
		ids, err := d.appDeletions(ctx, a.Client, all, now)
		if err != nil {
			return nil, err
		}
		out = append(out, stoppedApp{Client: a.Client, Name: appLabel(l, a.Client), Refused: a.Refused, Deleted: len(ids)})
	}
	return out, nil
}

// standingRules lists the decisions still in force, for Settings.
func (d Deps) standingRules(ctx context.Context, l i18n.Localizer, now time.Time) ([]appRule, error) {
	rules, err := d.appRules(ctx)
	if err != nil {
		return nil, err
	}
	var out []appRule
	for client, r := range rules {
		switch {
		case r.Block:
			out = append(out, appRule{Client: client, Name: appLabel(l, client), Blocked: true})
		case r.Allowed(now):
			out = append(out, appRule{Client: client, Name: appLabel(l, client), Until: r.AllowUntil})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// appRoutes are the owner's answers about an app the brake stopped:
// restore what it deleted, let it delete for an hour, keep blocking it, or
// go back to judging it afresh.
func (d Deps) appRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /tasks/apps", func(w http.ResponseWriter, r *http.Request) {
		ctx, now, ret := r.Context(), time.Now(), returnTo(r)
		client, action := r.FormValue("app"), r.FormValue("action")
		svc := tasksvc.NewTaskService(taskdb.NewStore(d.DB), nil)
		if action == "restore" {
			all, err := svc.ListIncludingDeleted(ctx)
			if err != nil {
				d.fail(w, err)
				return
			}
			ids, err := d.appDeletions(ctx, client, all, now)
			if err != nil {
				d.fail(w, err)
				return
			}
			done := 0
			for _, id := range ids {
				err := svc.Restore(ctx, id)
				if taskstore.IsNotFound(err) || errors.Is(err, taskstore.ErrPurged) {
					continue
				}
				if err != nil {
					d.fail(w, err)
					return
				}
				done++
			}
			back(w, r, ret, "Restored {{.Count}} tasks.", done)
			return
		}
		rules, err := d.appRules(ctx)
		if err != nil {
			d.fail(w, err)
			return
		}
		notice := ""
		switch action {
		case "allow":
			// Past the hour the app is judged again, by what it does from then on.
			rules[client], notice = caldav.AppRule{AllowUntil: now.Add(caldav.AllowFor)}, "That app can delete freely for the next hour."
		case "block":
			rules[client], notice = caldav.AppRule{Block: true}, "That app's deletions will be refused until you change this under Settings."
		case "forget":
			// Keep the moment, so what the app did before isn't held against it.
			rules[client], notice = caldav.AppRule{AllowUntil: now}, "That app is back to normal."
		default:
			http.Error(w, "Unknown action.", http.StatusBadRequest)
			return
		}
		for name, rule := range rules { // drop what no longer says anything
			if !rule.Block && now.Sub(rule.AllowUntil) > 48*time.Hour {
				delete(rules, name)
			}
		}
		if err := settings.Set(ctx, d.DB, settings.CalDAVAppRules, rules.String(), false); err != nil {
			d.fail(w, err)
			return
		}
		back(w, r, ret, notice)
	})
}
