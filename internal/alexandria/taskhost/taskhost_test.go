package taskhost

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/alexandria/caldav"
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
	if w := send(t, h, "Wiper/2.0 okhttp", http.MethodDelete, tasksList+"one.ics", ""); w.Code != http.StatusNoContent {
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
	if !del.Deleted() || del.Client != "Wiper" || del.List != "tasks" || del.ObjectID != "one" || del.Agent != "Wiper/2.0 okhttp" {
		t.Errorf("deletion recorded as %+v", del)
	}
	if refused.Method != http.MethodDelete || refused.ObjectID != "" || refused.Status != http.StatusForbidden || refused.Deleted() {
		t.Errorf("refused list delete recorded as %+v", refused)
	}
	if first.Method != http.MethodPut || first.Status != http.StatusCreated || first.Client != "Tidy" {
		t.Errorf("creation recorded as %+v", first)
	}
	by, err := caldav.Deleters(ctx, d.DB, "tasks", []string{"one", "other"})
	if err != nil || len(by) != 1 || by["one"].Client != "Wiper" {
		t.Errorf("Deleters = %+v, %v", by, err)
	}
	if by, err := caldav.Deleters(ctx, d.DB, "events", []string{"one"}); err != nil || len(by) != 0 {
		t.Errorf("Deleters for the other list = %+v, %v", by, err)
	}
}
