package taskhost

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/alexandria/caldav"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/alexandria/settings"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/alexandria/taskdb"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/testenv"
)

const (
	tasksList  = Prefix + caldav.TasksCollection
	eventsList = Prefix + caldav.EventsCollection
)

func vtodo(uid, summary string) string {
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Test//EN\r\nBEGIN:VTODO\r\nUID:" + uid +
		"\r\nDTSTAMP:20261130T000000Z\r\nSUMMARY:" + summary + "\r\nSTATUS:NEEDS-ACTION\r\nEND:VTODO\r\nEND:VCALENDAR\r\n"
}

// send makes one CalDAV request as the named app and returns the answer.
func send(t *testing.T, h http.Handler, app, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	if body != "" {
		r.Header.Set("Content-Type", "text/calendar; charset=utf-8")
	}
	r.Header.Set("User-Agent", app)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func put(t *testing.T, h http.Handler, app, id string) {
	t.Helper()
	if w := send(t, h, app, http.MethodPut, tasksList+id+".ics", vtodo(id, "Task "+id)); w.Code != http.StatusCreated {
		t.Fatalf("PUT %s = %d %s", id, w.Code, w.Body)
	}
}

func live(t *testing.T, d Deps) int {
	t.Helper()
	list, err := taskdb.NewStore(d.DB).List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return len(list)
}

func TestListsCannotBeDeletedOrAdded(t *testing.T) {
	d := Deps{DB: testenv.Database(t).DB}
	h := CalDAV(d)
	put(t, h, "Tidy/1.0", "keep")
	for _, target := range []string{tasksList, strings.TrimSuffix(tasksList, "/"), eventsList, Prefix + "/user/calendars/"} {
		for _, method := range []string{http.MethodDelete, "MKCOL"} {
			if w := send(t, h, "Wiper/2.0", method, target, ""); w.Code != http.StatusForbidden {
				t.Errorf("%s %s = %d, want 403", method, target, w.Code)
			}
		}
	}
	if n := live(t, d); n != 1 {
		t.Fatalf("live tasks = %d, want 1", n)
	}
	for _, target := range []string{tasksList, eventsList} {
		allow := send(t, h, "Wiper/2.0", http.MethodOptions, target, "").Header().Get("Allow")
		if allow == "" || strings.Contains(allow, "DELETE") || strings.Contains(allow, "MKCOL") || !strings.Contains(allow, "PROPFIND") {
			t.Errorf("OPTIONS %s Allow = %q", target, allow)
		}
	}
	if allow := send(t, h, "Tidy/1.0", http.MethodOptions, tasksList+"keep.ics", "").Header().Get("Allow"); !strings.Contains(allow, "DELETE") {
		t.Errorf("a task's Allow = %q, want DELETE in it", allow)
	}
}

func TestWritesAreRecordedWithTheApp(t *testing.T) {
	d := Deps{DB: testenv.Database(t).DB}
	h := CalDAV(d)
	ctx := context.Background()
	put(t, h, "Tidy/1.0 (Android)", "one")
	if w := send(t, h, "Tidy/1.0 (Android)", http.MethodPut, tasksList+"one.ics", vtodo("one", "Renamed")); w.Code/100 != 2 {
		t.Fatalf("second PUT = %d", w.Code)
	}
	if w := send(t, h, "Wiper/2.0 okhttp", http.MethodDelete, tasksList, ""); w.Code != http.StatusForbidden {
		t.Fatalf("list DELETE = %d", w.Code)
	}
	if w := send(t, h, "Sweeper/2.0 okhttp", http.MethodDelete, tasksList+"one.ics", ""); w.Code != http.StatusNoContent {
		t.Fatalf("DELETE = %d %s", w.Code, w.Body)
	}
	send(t, h, "Reader/1.0", "PROPFIND", tasksList, "") // reads are not recorded
	changes, err := caldav.Changes(ctx, d.DB, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 4 {
		t.Fatalf("recorded %d changes, want 4: %+v", len(changes), changes)
	}
	del, refused, first := changes[0], changes[1], changes[3]
	if !del.Deleted() || del.Client != "Sweeper" || del.List != "tasks" || del.ObjectID != "one" || del.Agent != "Sweeper/2.0 okhttp" {
		t.Errorf("deletion recorded as %+v", del)
	}
	if refused.Method != http.MethodDelete || refused.ObjectID != "" || refused.Status != http.StatusForbidden || refused.Deleted() {
		t.Errorf("refused list delete recorded as %+v", refused)
	}
	if first.Method != http.MethodPut || first.Status != http.StatusCreated || first.Client != "Tidy" {
		t.Errorf("creation recorded as %+v", first)
	}
	by, err := caldav.Deleters(ctx, d.DB, "tasks", []string{"one", "other"})
	if err != nil || len(by) != 1 || by["one"].Client != "Sweeper" {
		t.Errorf("Deleters = %+v, %v", by, err)
	}
	if by, err := caldav.Deleters(ctx, d.DB, "events", []string{"one"}); err != nil || len(by) != 0 {
		t.Errorf("Deleters for the other list = %+v, %v", by, err)
	}
}

func del(t *testing.T, h http.Handler, app, id string) int {
	t.Helper()
	return send(t, h, app, http.MethodDelete, tasksList+id+".ics", "").Code
}

func ids(prefix string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = prefix + string(rune('a'+i/26)) + string(rune('a'+i%26))
	}
	return out
}

func setRules(t *testing.T, d Deps, rules caldav.AppRules) {
	t.Helper()
	if err := settings.Set(context.Background(), d.DB, settings.CalDAVAppRules, rules.String(), false); err != nil {
		t.Fatal(err)
	}
}

// What the task app of November 2026 did on every sync: ask to delete the
// list, then delete each task. Now the first refusal stops the rest.
func TestAnAppThatAsksToDeleteTheListIsStopped(t *testing.T) {
	d := Deps{DB: testenv.Database(t).DB}
	h := CalDAV(d)
	tasks := ids("t", 4)
	for _, id := range tasks {
		put(t, h, "Tidy/1.0", id)
	}
	send(t, h, "Wiper/2.0", "MKCALENDAR", Prefix+"/user/calendars/1-WIPER-LIST", "")
	if code := send(t, h, "Wiper/2.0", http.MethodDelete, tasksList, "").Code; code != http.StatusForbidden {
		t.Fatalf("list DELETE = %d", code)
	}
	for _, id := range tasks {
		if code := del(t, h, "Wiper/2.0", id); code != http.StatusForbidden {
			t.Fatalf("DELETE %s = %d, want 403", id, code)
		}
	}
	if n := live(t, d); n != 4 {
		t.Fatalf("live = %d, want all 4", n)
	}
	// Another app is not held to account for it, and a newer version of the
	// stopped one is the same app.
	if code := del(t, h, "Tidy/1.0", tasks[0]); code != http.StatusNoContent {
		t.Fatalf("another app's DELETE = %d", code)
	}
	if code := del(t, h, "Wiper/2.1 (new build)", tasks[1]); code != http.StatusForbidden {
		t.Fatalf("the stopped app under a new version = %d", code)
	}
	stopped, err := caldav.StoppedApps(context.Background(), d.DB, caldav.AppRules{}, time.Now())
	if err != nil || len(stopped) != 1 || stopped[0].Client != "Wiper" || stopped[0].Refused != 5 {
		t.Fatalf("StoppedApps = %+v, %v", stopped, err)
	}
	// Reads and writes still work for it.
	if code := send(t, h, "Wiper/2.0", http.MethodPut, tasksList+"new.ics", vtodo("new", "New")).Code; code != http.StatusCreated {
		t.Fatalf("a stopped app's PUT = %d", code)
	}

	// "Let it" covers an hour; the refusals before it no longer count.
	setRules(t, d, caldav.AppRules{"Wiper": {AllowUntil: time.Now().Add(caldav.AllowFor)}})
	if code := del(t, h, "Wiper/2.0", tasks[1]); code != http.StatusNoContent {
		t.Fatalf("allowed DELETE = %d", code)
	}
	if stopped, _ := caldav.StoppedApps(context.Background(), d.DB, caldav.AppRules{"Wiper": {AllowUntil: time.Now().Add(time.Hour)}}, time.Now()); len(stopped) != 0 {
		t.Fatalf("an allowed app is still listed: %+v", stopped)
	}
	// When the hour is over it is judged afresh: quiet, so not stopped...
	setRules(t, d, caldav.AppRules{"Wiper": {AllowUntil: time.Now().Add(-time.Millisecond)}})
	if code := del(t, h, "Wiper/2.0", tasks[2]); code != http.StatusNoContent {
		t.Fatalf("DELETE after the hour = %d", code)
	}
	// ...until it asks for the list again.
	send(t, h, "Wiper/2.0", http.MethodDelete, tasksList, "")
	if code := del(t, h, "Wiper/2.0", tasks[3]); code != http.StatusForbidden {
		t.Fatalf("DELETE after asking for the list again = %d", code)
	}

	// "Keep blocking" refuses every deletion, whatever the app has done.
	setRules(t, d, caldav.AppRules{"Tidy": {Block: true}})
	if code := del(t, h, "Tidy/1.0", tasks[3]); code != http.StatusForbidden {
		t.Fatalf("a blocked app's DELETE = %d", code)
	}
	if stopped, _ := caldav.StoppedApps(context.Background(), d.DB, caldav.AppRules{"Tidy": {Block: true}, "Wiper": {Block: true}}, time.Now()); len(stopped) != 0 {
		t.Fatalf("apps the owner blocked are still listed: %+v", stopped)
	}
}

// Deleting most of a list at once stops an app too; a clean-up of part of a
// long list, or of a short list, does not.
func TestDeletingMostOfAListAtOnceIsStopped(t *testing.T) {
	deleteAll := func(t *testing.T, total, attempt int) (deleted, refused, left int) {
		d := Deps{DB: testenv.Database(t).DB}
		h := CalDAV(d)
		tasks := ids("t", total)
		for _, id := range tasks {
			put(t, h, "Tidy/1.0", id)
		}
		for _, id := range tasks[:attempt] {
			switch code := del(t, h, "Sweeper/3", id); code {
			case http.StatusNoContent:
				deleted++
			case http.StatusForbidden:
				refused++
			default:
				t.Fatalf("DELETE = %d", code)
			}
		}
		return deleted, refused, live(t, d)
	}
	for _, c := range []struct {
		name                                   string
		total, attempt, deleted, refused, left int
	}{
		{"a short list, all of it", 5, 5, 5, 0, 0},
		{"twelve, all of them", 12, 12, 10, 2, 2},
		{"eighteen, all of them", 18, 18, 10, 8, 8},
		{"eleven of forty", 40, 11, 11, 0, 29},
		{"all of forty", 40, 40, 21, 19, 19},
	} {
		t.Run(c.name, func(t *testing.T) {
			deleted, refused, left := deleteAll(t, c.total, c.attempt)
			if deleted != c.deleted || refused != c.refused || left != c.left {
				t.Errorf("deleted %d, refused %d, left %d; want %d, %d, %d", deleted, refused, left, c.deleted, c.refused, c.left)
			}
		})
	}
}
