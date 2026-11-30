package caldav

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"time"
)

// The brake stops an app that sets about emptying a list. Deletions go to
// Deleted Tasks and Deleted Events, so nothing it removes is lost, but an app
// that deletes everything on every sync also deletes whatever is restored or
// added in between, which is what one did for a week in November 2026.
//
// It goes by the name the app gives for itself (AppName): a guard against an
// app that misbehaves, not against one that lies.

const (
	// brakeAfter is how many of a list's tasks or events an app may delete
	// in brakeWindow before the brake looks at how much of the list is left.
	brakeAfter  = 10
	brakeWindow = 10 * time.Minute
	// A request to delete the list itself counts against the app for listWindow.
	listWindow = time.Hour
	// Once stopped, an app stays stopped while it keeps trying, and for
	// brakeMemory after its last try.
	brakeMemory = 24 * time.Hour
	// AllowFor is how long the owner's "let it" lasts.
	AllowFor = time.Hour
)

// AppRule is what the owner decided about one app.
type AppRule struct {
	// Block refuses every deletion the app asks for until the owner lifts it.
	Block bool `json:"block,omitempty"`
	// AllowUntil lets the app delete freely until then. After it, the app is
	// judged only by what it does from then on.
	AllowUntil time.Time `json:"allow_until,omitzero"`
}

// AppRules are the owner's decisions, by app name.
type AppRules map[string]AppRule

// ParseAppRules reads the stored rules; anything unreadable is no rules.
func ParseAppRules(stored string) AppRules {
	rules := AppRules{}
	if stored != "" {
		_ = json.Unmarshal([]byte(stored), &rules)
	}
	return rules
}

// String is the form ParseAppRules reads.
func (r AppRules) String() string {
	out, _ := json.Marshal(r)
	return string(out)
}

// Allowed reports whether the owner's "let it" still covers the app.
func (r AppRule) Allowed(now time.Time) bool { return !r.Block && now.Before(r.AllowUntil) }

// stopped decides whether an app's deletions from a list are refused. live
// counts what is left in the list and is only asked when the count matters.
func stopped(ctx context.Context, db RecordDB, client, list string, rule AppRule, now time.Time, live func(context.Context, string) (int, error)) (bool, error) {
	if rule.Block {
		return true, nil
	}
	if rule.Allowed(now) {
		return false, nil
	}
	since := now.Add(-brakeMemory)
	if rule.AllowUntil.After(since) {
		since = rule.AllowUntil
	}
	var refused, wholeList, deleted int
	err := db.QueryRowContext(ctx, `SELECT
 count(*) FILTER (WHERE blocked AND collection=$2),
 count(*) FILTER (WHERE method='DELETE' AND object_id='' AND collection IN ($2,'') AND at > $4),
 count(*) FILTER (WHERE method='DELETE' AND object_id<>'' AND collection=$2 AND status BETWEEN 200 AND 299 AND at > $5)
 FROM alexandria_dav_change WHERE client=$1 AND at > $3`,
		client, list, since, laterOf(since, now.Add(-listWindow)), laterOf(since, now.Add(-brakeWindow))).Scan(&refused, &wholeList, &deleted)
	if err != nil {
		return false, err
	}
	if refused > 0 || wholeList > 0 {
		return true, nil
	}
	if deleted < brakeAfter {
		return false, nil
	}
	left, err := live(ctx, list)
	if err != nil {
		return false, err
	}
	// More deleted in the window than is left: over half the list is gone.
	return deleted > left, nil
}

func laterOf(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// Brake refuses a task's or event's deletion when the app asking has been
// stopped. It sits inside RecordWrites, which records the refusal. If the
// brake can't decide (the database failed), the deletion goes ahead: what is
// deleted can be restored, and an app must not be locked out by a fault here.
func Brake(next http.Handler, db RecordDB, prefix string, rules func(context.Context) (AppRules, error), live func(context.Context, string) (int, error), logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		list, objectID := target(prefix, r.URL.Path)
		if r.Method != http.MethodDelete || objectID == "" || list == "" {
			next.ServeHTTP(w, r)
			return
		}
		client := AppName(r.UserAgent())
		all, err := rules(r.Context())
		stop := false
		if err == nil {
			stop, err = stopped(r.Context(), db, client, list, all[client], time.Now(), live)
		}
		if err != nil && logger != nil {
			logger.Warn("caldav brake could not decide; allowing", "client", client, "list", list, "err", err)
		}
		if !stop {
			next.ServeHTTP(w, r)
			return
		}
		if m, ok := w.(interface{ markBlocked() }); ok {
			m.markBlocked()
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, "Alexandria has stopped this app from deleting. Open Alexandria in a browser to allow it.\n")
	})
}

// StoppedApp is an app the brake has refused, for the owner to decide about.
type StoppedApp struct {
	Client   string
	Refused  int // deletions refused since it was stopped
	LastSeen time.Time
}

// StoppedApps lists the apps refused in the last day that the owner has not
// yet decided about, most recent first.
func StoppedApps(ctx context.Context, db RecordDB, rules AppRules, now time.Time) ([]StoppedApp, error) {
	rows, err := db.QueryContext(ctx, `SELECT client, count(*), max(at) FROM alexandria_dav_change
 WHERE blocked AND at > $1 GROUP BY client ORDER BY max(at) DESC`, now.Add(-brakeMemory))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StoppedApp
	for rows.Next() {
		var a StoppedApp
		if err := rows.Scan(&a.Client, &a.Refused, &a.LastSeen); err != nil {
			return nil, err
		}
		if rule := rules[a.Client]; rule.Block || !a.LastSeen.After(rule.AllowUntil) {
			continue // the owner already answered
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
