package library

import (
	"strings"
	"testing"
)

const syntheticTodo = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Test//EN\r\nBEGIN:VTODO\r\nUID:%s\r\nDTSTAMP:20261130T000000Z\r\nSUMMARY:Synthetic %s\r\nSTATUS:NEEDS-ACTION\r\nEND:VTODO\r\nEND:VCALENDAR\r\n"

// dav makes a CalDAV request as the named app, signed in as the owner.
func (b browser) dav(app, method, target, body string) int {
	b.t.Helper()
	headers := map[string]string{"User-Agent": app}
	if body != "" {
		headers["Content-Type"] = "text/calendar; charset=utf-8"
	}
	return b.do(method, "/caldav/user/calendars/"+target, body, headers, true).Code
}

func (b browser) davPut(app, id string) {
	b.t.Helper()
	if code := b.dav(app, "PUT", "tasks/"+id+".ics", strings.ReplaceAll(strings.ReplaceAll(syntheticTodo, "%s\r\nDTSTAMP", id+"\r\nDTSTAMP"), "Synthetic %s", "Synthetic "+id)); code != 201 {
		b.t.Fatalf("PUT %s = %d", id, code)
	}
}

// What an app deletes over CalDAV is traced to it: Deleted Tasks names the
// app, and Settings lists what each app did.
func TestDeletedTasksNameTheAppThatDeletedThem(t *testing.T) {
	r, _, _ := fixture(t)
	b := browser{t, r}
	b.davPut("Tidy/1.0 (Android)", "one")
	b.davPut("Tidy/1.0 (Android)", "two")
	if code := b.dav("Wiper/2.0 okhttp", "DELETE", "tasks/one.ics", ""); code != 204 {
		t.Fatalf("DELETE = %d", code)
	}
	// Deleted in the browser: no app to name.
	if got := b.do("POST", "/tasks/two/delete", "return=%2F", sameSite, true); got.Code != 303 {
		t.Fatalf("browser delete = %d", got.Code)
	}
	trash := b.do("GET", "/?show=deleted", "", nil, true).Body.String()
	if strings.Count(trash, "Deleted by Wiper") != 1 || strings.Contains(trash, "Deleted by Tidy") {
		t.Fatalf("Deleted Tasks should name Wiper once and nobody else:\n%s", trash)
	}
	settings := b.do("GET", "/settings/calendar", "", nil, true).Body.String()
	for _, want := range []string{"Recent Changes by CalDAV Apps", "Wiper · Deleted a task", "Tidy · Added a task"} {
		if !strings.Contains(settings, want) {
			t.Errorf("Settings lacks %q", want)
		}
	}
	// Restored and deleted again in the browser: the app's old deletion no longer applies.
	if got := b.do("POST", "/tasks/bulk", "action=restore&return=%2F&id=one", sameSite, true); got.Code != 303 {
		t.Fatalf("restore = %d", got.Code)
	}
	if _, err := r.db.Exec(`UPDATE alexandria_dav_change SET at = at - interval '1 minute'`); err != nil {
		t.Fatal(err)
	}
	if got := b.do("POST", "/tasks/one/delete", "return=%2F", sameSite, true); got.Code != 303 {
		t.Fatalf("second browser delete = %d", got.Code)
	}
	if trash := b.do("GET", "/?show=deleted", "", nil, true).Body.String(); strings.Contains(trash, "Deleted by Wiper") {
		t.Fatal("a task later deleted in the browser still names the app")
	}
}
