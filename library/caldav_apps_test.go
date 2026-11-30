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

// An app that asks to delete the task list is stopped, and Today asks the
// owner what to do about it.
func TestAStoppedAppIsPutToTheOwner(t *testing.T) {
	r, db, _ := fixture(t)
	b := browser{t, r}
	for _, id := range []string{"one", "two", "three"} {
		b.davPut("Tidy/1.0", id)
	}
	if home := b.do("GET", "/", "", nil, true).Body.String(); strings.Contains(home, "app-stopped") {
		t.Fatal("Today shows a stopped app before any was stopped")
	}
	// It deletes one, then asks for the whole list and is refused the rest.
	if code := b.dav("Wiper/2.0", "DELETE", "tasks/one.ics", ""); code != 204 {
		t.Fatalf("first DELETE = %d", code)
	}
	if code := b.dav("Wiper/2.0", "DELETE", "tasks/", ""); code != 403 {
		t.Fatalf("list DELETE = %d", code)
	}
	for _, id := range []string{"two", "three"} {
		if code := b.dav("Wiper/2.0", "DELETE", "tasks/"+id+".ics", ""); code != 403 {
			t.Fatalf("DELETE %s = %d, want 403", id, code)
		}
	}
	home := b.do("GET", "/", "", nil, true).Body.String()
	for _, want := range []string{"Wiper was stopped from deleting.", "It had deleted 1 task before that", `name="app" value="Wiper"`, `value="restore"`, `value="block"`, `value="allow"`} {
		if !strings.Contains(home, want) {
			t.Fatalf("Today lacks %q", want)
		}
	}
	act := func(action, ret string) string {
		t.Helper()
		got := b.do("POST", "/tasks/apps", "app=Wiper&action="+action+"&return="+ret, sameSite, true)
		if got.Code != 303 {
			t.Fatalf("%s = %d %s", action, got.Code, got.Body)
		}
		return got.Header().Get("Location")
	}
	if got := b.do("POST", "/tasks/apps", "app=Wiper&action=restore", nil, true); got.Code == 303 {
		t.Fatal("an answer from another site was accepted")
	}
	if loc := act("restore", "%2F"); !strings.Contains(loc, "notice_n=1") {
		t.Fatalf("restore went to %s", loc)
	}
	var live int
	if err := db.QueryRow(`SELECT count(*) FROM alexandria_tasks WHERE NOT deleted`).Scan(&live); err != nil || live != 3 {
		t.Fatalf("live after restore = %d %v", live, err)
	}
	// Keep blocking: the banner goes, the refusals stay, Settings can lift it.
	act("block", "%2F")
	if home := b.do("GET", "/", "", nil, true).Body.String(); strings.Contains(home, "app-stopped") {
		t.Fatal("the banner stays after the owner chose to keep blocking")
	}
	if code := b.dav("Wiper/2.0", "DELETE", "tasks/two.ics", ""); code != 403 {
		t.Fatalf("a blocked app's DELETE = %d", code)
	}
	settings := b.do("GET", "/settings/calendar", "", nil, true).Body.String()
	for _, want := range []string{"Blocked from deleting until you change this.", "Stop blocking", "Wiper · Was stopped from deleting a task", "Wiper · Tried to delete the whole list"} {
		if !strings.Contains(settings, want) {
			t.Errorf("Settings lacks %q", want)
		}
	}
	// Stop blocking: back to normal, and its earlier refusals aren't held against it.
	act("forget", "%2Fsettings%2Fcalendar%3Fsection%3Ddav-changes%23dav-changes")
	if code := b.dav("Wiper/2.0", "DELETE", "tasks/two.ics", ""); code != 204 {
		t.Fatalf("DELETE once unblocked = %d", code)
	}
	// Stopped again, then let through for an hour.
	b.dav("Wiper/2.0", "DELETE", "tasks/", "")
	if code := b.dav("Wiper/2.0", "DELETE", "tasks/three.ics", ""); code != 403 {
		t.Fatalf("DELETE after asking for the list again = %d", code)
	}
	act("allow", "%2F")
	if code := b.dav("Wiper/2.0", "DELETE", "tasks/three.ics", ""); code != 204 {
		t.Fatalf("DELETE while let through = %d", code)
	}
	if settings := b.do("GET", "/settings/calendar", "", nil, true).Body.String(); !strings.Contains(settings, "Can delete freely until") || !strings.Contains(settings, "End now") {
		t.Error("Settings doesn't show the hour the app was given")
	}
	if home := b.do("GET", "/", "", nil, true).Body.String(); strings.Contains(home, "app-stopped") {
		t.Fatal("the banner stays while the app is let through")
	}
	if got := b.do("POST", "/tasks/apps", "app=Wiper&action=bogus", sameSite, true); got.Code != 400 {
		t.Fatalf("an unknown answer = %d", got.Code)
	}
}
