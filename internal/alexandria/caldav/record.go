package caldav

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"path"
	"strings"
	"time"
	"unicode"
)

// Every app signs in over CalDAV with the same account, so the only thing
// that tells one from another is what it calls itself. Each write is recorded
// under that name: when a task app emptied the list in November 2026 the
// server could not say which app had done it.

// RecordDB is the database the record of changes is kept in.
type RecordDB interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// Change is one recorded CalDAV write.
type Change struct {
	At       time.Time
	Client   string // the app's name, from AppName
	Agent    string // its User-Agent as sent, shortened
	Method   string
	List     string // "tasks", "events", or "" for anything else
	ObjectID string // empty when the request named a list
	Status   int
	Blocked  bool // refused by the wipe brake
}

// Deleted reports whether the change removed a task or event.
func (c Change) Deleted() bool {
	return c.Method == http.MethodDelete && c.ObjectID != "" && c.Status >= 200 && c.Status < 300
}

// recorded are the methods that change something, or try to.
var recorded = map[string]bool{http.MethodPut: true, http.MethodDelete: true, "MKCALENDAR": true, "MKCOL": true, "MOVE": true, "COPY": true}

// AppName is the name an app is recorded under: the product at the head of
// its User-Agent, without the version, so an update doesn't make it a new app.
// Apple's sync services lead with the system, so theirs is added; browsers all
// lead with Mozilla. It is what the app says about itself and nothing more.
func AppName(userAgent string) string {
	fields := strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, userAgent))
	if len(fields) == 0 {
		return ""
	}
	name, _, _ := strings.Cut(fields[0], "/")
	switch name {
	case "Mozilla":
		name = "Browser"
	case "macOS", "iOS", "iPadOS", "watchOS", "visionOS":
		if service, _, _ := strings.Cut(fields[len(fields)-1], "/"); len(fields) > 1 && service != "" {
			name += " (" + service + ")"
		}
	}
	return short(name, 60)
}

func short(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// target names the list and the object a CalDAV path points at.
func target(prefix, urlPath string) (list, objectID string) {
	p := strings.TrimPrefix(urlPath, prefix)
	if !strings.HasSuffix(p, "/") && !isObjectPath(p) {
		p += "/"
	}
	switch {
	case strings.HasPrefix(p, TasksCollection):
		list = "tasks"
	case strings.HasPrefix(p, EventsCollection):
		list = "events"
	}
	if isObjectPath(p) {
		objectID = strings.TrimSuffix(path.Base(p), ".ics")
	}
	return list, objectID
}

// statusWriter keeps the status a handler answered with.
type statusWriter struct {
	http.ResponseWriter
	status  int
	blocked bool
}

func (s *statusWriter) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

func (s *statusWriter) markBlocked() { s.blocked = true }

// RecordWrites records every CalDAV request that changes something, or tries
// to, after it is answered. A failure to record is logged and never changes
// the answer.
func RecordWrites(next http.Handler, db RecordDB, prefix string, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !recorded[r.Method] {
			next.ServeHTTP(w, r)
			return
		}
		sw := &statusWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r)
		if sw.status == 0 {
			sw.status = http.StatusOK
		}
		c := Change{Client: AppName(r.UserAgent()), Agent: short(r.UserAgent(), 200), Method: r.Method, Status: sw.status, Blocked: sw.blocked}
		c.List, c.ObjectID = target(prefix, r.URL.Path)
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
		defer cancel()
		err := recordChange(ctx, db, c)
		if logger == nil {
			return
		}
		if err != nil {
			logger.Warn("caldav write not recorded", "client", c.Client, "method", c.Method, "list", c.List, "status", c.Status, "err", err)
			return
		}
		logger.Info("caldav write", "client", c.Client, "method", c.Method, "list", c.List, "object", c.ObjectID != "", "status", c.Status, "blocked", c.Blocked)
	})
}

func recordChange(ctx context.Context, db RecordDB, c Change) error {
	_, err := db.ExecContext(ctx, `WITH gone AS (DELETE FROM alexandria_dav_change WHERE at < now()-interval '90 days')
 INSERT INTO alexandria_dav_change(client,agent,method,collection,object_id,status,blocked) VALUES($1,$2,$3,$4,$5,$6,$7)`,
		c.Client, c.Agent, short(c.Method, 20), c.List, short(c.ObjectID, 200), c.Status, c.Blocked)
	return err
}

const changeColumns = `at,client,agent,method,collection,object_id,status,blocked`

func scanChanges(rows *sql.Rows) ([]Change, error) {
	defer rows.Close()
	var out []Change
	for rows.Next() {
		var c Change
		if err := rows.Scan(&c.At, &c.Client, &c.Agent, &c.Method, &c.List, &c.ObjectID, &c.Status, &c.Blocked); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Changes lists the latest recorded writes, newest first.
func Changes(ctx context.Context, db RecordDB, limit int) ([]Change, error) {
	rows, err := db.QueryContext(ctx, `SELECT `+changeColumns+` FROM alexandria_dav_change ORDER BY at DESC,id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	return scanChanges(rows)
}

// Deleters finds, for each id in a list, the latest deletion an app made of
// it. A task deleted in the browser or by an assistant has none; and one
// deleted by an app, restored, then deleted elsewhere still has the app's, so
// callers compare the time with when the task was last changed.
func Deleters(ctx context.Context, db RecordDB, list string, ids []string) (map[string]Change, error) {
	out := map[string]Change{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT ON (object_id) `+changeColumns+` FROM alexandria_dav_change
 WHERE method='DELETE' AND collection=$1 AND status BETWEEN 200 AND 299 AND object_id=ANY($2)
 ORDER BY object_id, at DESC, id DESC`, list, ids)
	if err != nil {
		return nil, err
	}
	changes, err := scanChanges(rows)
	for _, c := range changes {
		out[c.ObjectID] = c
	}
	return out, err
}
