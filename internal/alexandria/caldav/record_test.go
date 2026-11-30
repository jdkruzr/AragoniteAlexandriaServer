package caldav

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAppName(t *testing.T) {
	for agent, want := range map[string]string{
		"2Do/3.0 (3/17/26; 2Do; okhttp3) Android/16":         "2Do",
		"Cfait/1.2.1 (Android)":                              "Cfait",
		"DAVx5/4.5.20-gplay ical4j/4.3.0 (at.techbee.jtx)":   "DAVx5",
		"macOS/26.7.1 (25G241) remindd/3976.11":              "macOS (remindd)",
		"iOS/26.1 (23B85) dataaccessd/1.0":                   "iOS (dataaccessd)",
		"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36": "Browser",
		"":            "",
		"  \x00\x07 ": "",
		"NoVersion":   "NoVersion",
	} {
		if got := AppName(agent); got != want {
			t.Errorf("AppName(%q) = %q, want %q", agent, got, want)
		}
	}
	if got := AppName(string(make([]rune, 0)) + "ABCDEFGHIJKLMNOPQRSTUVWXYZABCDEFGHIJKLMNOPQRSTUVWXYZABCDEFGHIJKLMNOPQRSTUVWXYZ/1"); len([]rune(got)) != 61 {
		t.Errorf("a long name is kept at 60 characters and an ellipsis, got %d", len([]rune(got)))
	}
}

func TestTarget(t *testing.T) {
	for p, want := range map[string][2]string{
		"/caldav/user/calendars/tasks/":         {"tasks", ""},
		"/caldav/user/calendars/tasks":          {"tasks", ""},
		"/caldav/user/calendars/tasks/abc.ics":  {"tasks", "abc"},
		"/caldav/user/calendars/events/x-1.ics": {"events", "x-1"},
		"/caldav/user/calendars/1-NEW-LIST":     {"", ""},
		"/caldav/":                              {"", ""},
	} {
		if list, id := target("/caldav", p); list != want[0] || id != want[1] {
			t.Errorf("target(%q) = %q, %q; want %q, %q", p, list, id, want[0], want[1])
		}
	}
}

// brokenDB fails every statement.
type brokenDB struct{ RecordDB }

func (brokenDB) ExecContext(context.Context, string, ...any) (sql.Result, error) {
	return nil, errors.New("database is down")
}

func TestAFailedRecordDoesNotChangeTheAnswer(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	w := httptest.NewRecorder()
	RecordWrites(next, brokenDB{}, "/caldav", nil).ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/caldav/user/calendars/tasks/a.ics", nil))
	if w.Code != http.StatusNoContent {
		t.Fatalf("answer = %d, want 204", w.Code)
	}
}
