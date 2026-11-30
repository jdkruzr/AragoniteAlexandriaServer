package caldav

import (
	"io"
	"net/http"
	"strings"
)

// isObjectPath reports whether a CalDAV path names one task or event rather
// than a list, the calendar home or the root.
func isObjectPath(p string) bool { return strings.HasSuffix(p, ".ics") }

// CollectionGuard keeps the lists themselves from being deleted or created
// over CalDAV. The go-webdav library answers OPTIONS on a list with DELETE
// and MKCOL among the allowed methods, which invites an app to replace the
// list with its own; a task app did exactly that in November 2026, and went on
// to delete every task one at a time when the list would not go. The lists
// are fixed, so both methods are refused outright and no longer advertised.
func CollectionGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isObjectPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		switch r.Method {
		case http.MethodDelete, "MKCOL": // MKCALENDAR is already answered 405 by the library
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "This list is fixed: it can't be deleted or replaced, and new lists can't be added.\n")
		case http.MethodOptions:
			next.ServeHTTP(&allowWriter{ResponseWriter: w}, r)
		default:
			next.ServeHTTP(w, r)
		}
	})
}

// allowWriter drops the methods CollectionGuard refuses from Allow.
type allowWriter struct {
	http.ResponseWriter
	done bool
}

func (a *allowWriter) fix() {
	if a.done {
		return
	}
	a.done = true
	h := a.Header()
	allow := strings.Join(h.Values("Allow"), ",")
	if allow == "" {
		return
	}
	var keep []string
	for _, m := range strings.Split(allow, ",") {
		switch m = strings.TrimSpace(m); m {
		case "", http.MethodDelete, "MKCOL", "MKCALENDAR":
		default:
			keep = append(keep, m)
		}
	}
	h.Set("Allow", strings.Join(keep, ", "))
}

func (a *allowWriter) WriteHeader(code int) {
	a.fix()
	a.ResponseWriter.WriteHeader(code)
}

func (a *allowWriter) Write(b []byte) (int, error) {
	a.fix()
	return a.ResponseWriter.Write(b)
}
