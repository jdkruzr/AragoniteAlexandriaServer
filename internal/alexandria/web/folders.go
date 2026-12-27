package web

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"

	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/alexandria/pg"
)

type autoFolder struct {
	ID, Title         string
	Direct, Count     int
	Selected, Missing bool
	Children          []*autoFolder
}
type folderPolicy struct {
	Mode                    string
	Revision                int64
	Folders                 []*autoFolder
	Allowed, Total, Pending int
}

func folderCounts(ctx context.Context, db pg.Querier, p *folderPolicy) error {
	return db.QueryRowContext(ctx, `SELECT count(*),count(*) FILTER(WHERE boox_auto_allowed(n.document_id)),count(*) FILTER(WHERE (f.pages OR f.recordings) AND f.allowed) FROM boox_search_notebooks n LEFT JOIN boox_auto_scope f ON f.notebook_id=n.document_id`).Scan(&p.Total, &p.Allowed, &p.Pending)
}
func loadFolders(ctx context.Context, db pg.Querier) (*folderPolicy, error) {
	p := &folderPolicy{}
	var raw []byte
	if err := db.QueryRowContext(ctx, `SELECT mode,revision,to_json(folders) FROM boox_auto_policy`).Scan(&p.Mode, &p.Revision, &raw); err != nil {
		return nil, err
	}
	var ids []string
	if err := json.Unmarshal(raw, &ids); err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `WITH counts AS (SELECT coalesce(body->>'parentUniqueId','') parent,count(*) n FROM boox_search_notebooks GROUP BY 1)
 SELECT f.id,f.title,f.parent,coalesce(c.n,0) FROM (
 SELECT document_id id,coalesce(body->>'title','') title,coalesce(body->>'parentUniqueId','') parent FROM boox_projection
 WHERE domain='notebook' AND body->>'type'='0' AND body->>'status'='1' AND body->>'uniqueId'=document_id AND NOT body ? 'commitType'
 UNION ALL SELECT '','','') f LEFT JOIN counts c ON c.parent=f.id ORDER BY lower(f.title),f.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	children := map[string][]*autoFolder{}
	for rows.Next() {
		f := &autoFolder{}
		var parent string
		if err = rows.Scan(&f.ID, &f.Title, &parent, &f.Direct); err != nil {
			return nil, err
		}
		children[parent] = append(children[parent], f)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var populate func(*autoFolder, int)
	populate = func(f *autoFolder, depth int) {
		seen[f.ID] = true
		f.Selected = slices.Contains(ids, f.ID)
		f.Count = f.Direct
		if f.ID != "" && depth < 64 {
			f.Children = children[f.ID]
			for _, child := range f.Children {
				populate(child, depth+1)
				f.Count += child.Count
			}
		}
	}
	p.Folders = children[""]
	for _, f := range p.Folders {
		populate(f, 1)
	}
	for _, id := range ids {
		if !seen[id] {
			p.Folders = append(p.Folders, &autoFolder{ID: id, Selected: true, Missing: true})
		}
	}
	return p, folderCounts(ctx, db, p)
}

func (d Deps) saveFolders(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 256<<10)
	if !d.Status.NativeBOOX || r.ParseForm() != nil {
		http.Error(w, "Invalid selection", 400)
		return
	}
	mode := r.PostForm.Get("mode")
	ids := r.PostForm["folder"]
	rev, e := strconv.ParseInt(r.PostForm.Get("revision"), 10, 64)
	if e != nil || !slices.Contains([]string{"all", "include", "exclude"}, mode) || mode != "all" && len(ids) == 0 {
		back(w, r, settingsTo("/settings/automatic", "folders"), "Select at least one folder.")
		return
	}
	ctx := r.Context()
	tx, e := d.DB.BeginTx(ctx, nil)
	if e != nil {
		d.fail(w, e)
		return
	}
	defer tx.Rollback()
	if _, e = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('boox-native-writes',0))"); e != nil {
		d.fail(w, e)
		return
	}
	var valid bool
	if ids == nil {
		ids = []string{}
	}
	e = tx.QueryRowContext(ctx, `UPDATE boox_auto_policy SET mode=$1,folders=CASE WHEN $1='all' THEN folders ELSE $2::text[] END,revision=revision+1
 WHERE revision=$3 AND NOT EXISTS(SELECT 1 FROM unnest($2::text[]) id WHERE id<>'' AND NOT id=ANY(folders) AND NOT EXISTS(SELECT 1 FROM boox_projection WHERE document_id=id AND domain='notebook' AND body->>'type'='0' AND body->>'status'='1' AND NOT body ? 'commitType')) RETURNING true`, mode, ids, rev).Scan(&valid)
	if e != nil || !valid {
		back(w, r, settingsTo("/settings/automatic", "folders"), "Folder settings changed. Reload and try again.")
		return
	}
	if _, e = tx.ExecContext(ctx, "SELECT boox_auto_refresh()"); e == nil {
		e = tx.Commit()
	}
	if e != nil {
		d.fail(w, e)
		return
	}
	back(w, r, settingsBack("/settings/automatic", "folders"), "")
}
