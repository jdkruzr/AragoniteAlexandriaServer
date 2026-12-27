package web

import (
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/testenv"
)

func TestAutomaticFoldersForm(t *testing.T) {
	db := testenv.Database(t).DB
	_, err := db.Exec(`INSERT INTO boox_projection(document_id,revision,domain,native_type,body)
 SELECT id,'1','notebook',kind,jsonb_build_object('uniqueId',id,'type',kind,'status',1,'parentUniqueId',parent,'title',id)
 FROM (VALUES ('Work','','0'),('Child','Work','0'),('Note','Child','1'),('Root','','1')) AS tree(id,parent,kind)`)
	if err != nil {
		t.Fatal(err)
	}
	d := Deps{DB: testenv.Request(t, db), PublicURL: "https://test.example", Status: Status{NativeBOOX: true}}
	h := Handler(d)
	call := func(method, path string, v url.Values) string {
		r := httptest.NewRequest(method, "/settings/automatic"+path, strings.NewReader(v.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", d.PublicURL)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 200 && w.Code != 303 {
			t.Fatal(w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	page := call("GET", "", nil)
	if !strings.Contains(page, "Work (1)") || !strings.Contains(page, "Child (1)") {
		t.Fatal("folder tree missing")
	}
	save := func(rev, mode, id string, want bool) {
		call("POST", "/folders", url.Values{"mode": {mode}, "revision": {rev}, "folder": {id}})
		var allowed, root bool
		if err := d.DB.QueryRowContext(t.Context(), "SELECT boox_auto_allowed('Note'),boox_auto_allowed('Root')").Scan(&allowed, &root); err != nil || allowed != want || root == want {
			t.Fatal(mode, allowed, root, err)
		}
	}
	save("1", "include", "Work", true)
	save("1", "exclude", "Work", true)
	save("2", "exclude", "Work", false)
	save("3", "include", "", false)
}
