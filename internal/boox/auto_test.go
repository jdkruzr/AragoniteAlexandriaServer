package boox

import (
	"context"
	"fmt"
	"github.com/jdkruzr/AragoniteAlexandriaServer/internal/alexandria/settings"
	"strings"
	"testing"
	"time"
)

func TestAutomaticProcessingWaitsForQuietNewNotes(t *testing.T) {
	s := indexFixture(t)
	ctx := context.Background()
	s.RecognitionEnabled = true
	cfg := MinutesConfig{Enabled: true, Transcriber: "synthetic-whisper", Summarizer: "synthetic-llm", Identity: "t1"}
	// age makes the notebook and every file in it look last changed d ago.
	age := func(d time.Duration) {
		t.Helper()
		ago := fmt.Sprintf("%d seconds", int(d.Seconds()))
		for _, q := range []string{`UPDATE boox_projection SET updated_at=now()-$1::interval WHERE document_id='note'`, `UPDATE boox_blob_version SET created_at=now()-$1::interval WHERE native_key LIKE '%/note/note/%'`} {
			if _, e := s.DB.ExecContext(ctx, q, ago); e != nil {
				t.Fatal(e)
			}
		}
	}
	run := func(a AutoConfig) bool {
		t.Helper()
		found, e := s.AutoProcess(ctx, a, cfg)
		if e != nil {
			t.Fatal(e)
		}
		return found
	}
	count := func(q string) int {
		t.Helper()
		var n int
		if e := s.DB.QueryRowContext(ctx, q).Scan(&n); e != nil {
			t.Fatal(e)
		}
		return n
	}
	on := AutoConfig{Recognize: true, Summarize: true, SummarizeQuiet: 10 * time.Minute}
	started := func(at time.Time) {
		t.Helper()
		if _, e := s.DB.ExecContext(ctx, `UPDATE alexandria_settings SET value=to_jsonb($2::text) WHERE key=$1`, settings.AutomaticSince, at.UTC().Format(time.RFC3339)); e != nil {
			t.Fatal(e)
		}
	}

	// Its clock starts the first time it has something to run, so changes
	// from before then are never swept up.
	age(6 * time.Minute)
	if run(on) {
		t.Fatal("processed a notebook that changed before automatic processing started")
	}
	if since, e := settings.Get(ctx, s.DB, settings.AutomaticSince, ""); e != nil || since == "" {
		t.Fatal("clock not started", since, e)
	}
	started(time.Now().Add(-time.Hour))
	// A notebook still being written isn't touched.
	age(time.Minute)
	if run(on) {
		t.Fatal("processed a notebook that isn't quiet yet")
	}
	// Quiet for five minutes: its new page is queued, once. Fresh files of
	// notebooks whose IDs share its prefix (note0, note1) aren't its files.
	age(6 * time.Minute)
	for _, k := range []string{"note0/shape/x#1", "note1/shape/x#1"} {
		if _, e := s.DB.ExecContext(ctx, `WITH v AS (INSERT INTO boox_blob_version(native_key,sha256,md5,bytes) VALUES($1,repeat('a',64),repeat('b',32),1) RETURNING id,native_key)
 INSERT INTO boox_blob_live(native_key,version_id) SELECT native_key,id FROM v`, s.uid()+"/note/"+k); e != nil {
			t.Fatal(e)
		}
	}
	if !run(on) || count(`SELECT count(*) FROM boox_page_index WHERE notebook_id='note' AND state='queued'`) != 1 {
		t.Fatal("new page not queued")
	}
	if run(on) {
		t.Fatal("queued the same page twice")
	}

	// A recording arrives; ten quiet minutes later the note is summarized.
	putNoteBlob(t, s, "resource/data/rec.mp3", syntheticONY1(t, []byte("ID3 synthetic mp3 body")))
	putNoteBlob(t, s, "resource/pb/res#1", syntheticResource("res", "Standup", "rec.mp3", 1791928241345, 61000))
	age(6 * time.Minute)
	if run(on) {
		t.Fatal("summarized before the note was quiet for ten minutes")
	}
	age(11 * time.Minute)
	if !run(on) || count(`SELECT count(*) FROM alexandria_note_minutes WHERE notebook_id='note' AND state='queued'`) != 1 {
		t.Fatal("note with a new recording not summarized")
	}
	if run(on) {
		t.Fatal("requested minutes again while queued")
	}
	// Finished (or failed) minutes for the same recording are left alone.
	if _, e := s.DB.ExecContext(ctx, `UPDATE alexandria_note_minutes SET state='failed'`); e != nil {
		t.Fatal(e)
	}
	if run(on) {
		t.Fatal("retried failed minutes automatically")
	}
	// A second recording is new: the note is summarized again.
	putNoteBlob(t, s, "resource/data/rec2.mp3", syntheticONY1(t, []byte("ID3 second body")))
	age(11 * time.Minute)
	if !run(on) {
		t.Fatal("new recording not summarized")
	}
	// With no wait set, a new recording is summarized as soon as it arrives.
	if _, e := s.DB.ExecContext(ctx, `UPDATE alexandria_note_minutes SET state='ready'`); e != nil {
		t.Fatal(e)
	}
	putNoteBlob(t, s, "resource/data/rec2b.mp3", syntheticONY1(t, []byte("ID3 restarted body")))
	age(time.Second)
	if run(on) {
		t.Fatal("summarized during the owner's ten-minute wait")
	}
	if !run(AutoConfig{Summarize: true}) {
		t.Fatal("a zero wait should summarize the new recording right away")
	}
	// Skipped notebooks are left alone.
	if _, e := s.DB.ExecContext(ctx, `UPDATE alexandria_note_minutes SET state='ready'; INSERT INTO alexandria_recognition_skip(source,notebook_id) VALUES('boox','note')`); e != nil {
		t.Fatal(e)
	}
	putNoteBlob(t, s, "resource/data/rec3.mp3", syntheticONY1(t, []byte("ID3 third body")))
	age(11 * time.Minute)
	if run(on) {
		t.Fatal("processed a skipped notebook")
	}
}

func TestAutomaticMinutesTraversesFinishedNotebooks(t *testing.T) {
	for _, size := range []int{21, 101} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			s := testService(t)
			ctx := context.Background()
			for i := 1; i <= size; i++ {
				id := fmt.Sprintf("survey-%03d", i)
				body := fmt.Sprintf(`{"uniqueId":%q,"type":1,"status":1,"pageNameList":[]}`, id)
				age := "3600 seconds"
				if _, err := s.DB.ExecContext(ctx, `INSERT INTO boox_projection(document_id,revision,domain,native_type,native_uid,body,updated_at) VALUES($1,'1-a','notebook','1',$2,$3,now()-$4::interval)`, id, s.uid(), body, age); err != nil {
					t.Fatal(err)
				}
				if _, err := s.DB.ExecContext(ctx, `WITH v AS (INSERT INTO boox_blob_version(native_key,sha256,md5,bytes,created_at) VALUES($1,repeat('a',64),repeat('b',32),1,now()-$2::interval) RETURNING id,native_key) INSERT INTO boox_blob_live(native_key,version_id) SELECT native_key,id FROM v`, s.uid()+"/note/"+id+"/resource/data/rec.mp3", age); err != nil {
					t.Fatal(err)
				}
				if i < size {
					raw := `[{"key":"resource/data/rec.mp3","sha256":"` + strings.Repeat("a", 64) + `"}]`
					if _, err := s.DB.ExecContext(ctx, `INSERT INTO alexandria_note_minutes(source,notebook_id,request_id,state,recordings) VALUES('boox',$1,gen_random_uuid(),'ready',$2)`, id, raw); err != nil {
						t.Fatal(err)
					}
				}
			}
			cfg := MinutesConfig{Enabled: true, Identity: "synthetic"}
			since := time.Now().Add(-2 * time.Hour)
			type result struct {
				found bool
				err   error
			}
			start := make(chan struct{})
			results := make(chan result, 2)
			for i := 0; i < 2; i++ {
				go func() {
					<-start
					found, err := pooled(s).autoSummarize(ctx, since, cfg, 10*time.Minute) // two workers, two connections
					results <- result{found, err}
				}()
			}
			close(start)
			queued := 0
			for i := 0; i < 2; i++ {
				r := <-results
				if r.err != nil {
					t.Fatal(r.err)
				}
				if r.found {
					queued++
				}
			}
			if queued != 1 {
				t.Fatalf("concurrent workers queued %d requests", queued)
			}
			var found bool
			var err error
			var state string
			if err = s.DB.QueryRowContext(ctx, `SELECT state FROM alexandria_note_minutes WHERE notebook_id=$1`, fmt.Sprintf("survey-%03d", size)).Scan(&state); err != nil || state != "queued" {
				t.Fatalf("last candidate: %s %v", state, err)
			}
			if found, err = s.autoSummarize(ctx, since, cfg, 10*time.Minute); err != nil || found {
				t.Fatalf("queued twice: %v %v", found, err)
			}
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			if _, err = s.autoSummarize(cancelled, since, cfg, 10*time.Minute); err == nil {
				t.Fatal("cancelled scan succeeded")
			}
		})
	}
}

func TestAutomaticFolders(t *testing.T) {
	s := indexFixture(t)
	s.RecognitionEnabled = true
	ctx := t.Context()
	exec := func(q string) {
		t.Helper()
		if _, err := s.DB.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	check := func(q string) {
		t.Helper()
		var ok bool
		if err := s.DB.QueryRowContext(ctx, "SELECT "+q).Scan(&ok); err != nil || !ok {
			t.Fatal(q, err)
		}
	}
	exec(`UPDATE boox_auto_policy SET mode='exclude',folders=ARRAY['']; SELECT boox_auto_refresh()`)
	check("NOT boox_auto_allowed('note')")
	if err := s.QueuePage(ctx, "note", 1); err != nil {
		t.Fatal(err)
	}
	check("EXISTS(SELECT 1 FROM boox_page_index WHERE state='queued' AND NOT automatic)")
	exec(`UPDATE boox_page_index SET state='ready',text='old';
 UPDATE boox_projection SET body=body||'{"title":"edit"}' WHERE document_id='note'`)
	check("EXISTS(SELECT 1 FROM boox_page_index WHERE state='cancelled' AND automatic)")
	exec(`INSERT INTO boox_projection(document_id,revision,domain,native_type,native_uid,body) SELECT 'work','1','notebook','0',native_uid,'{"uniqueId":"work","type":0,"status":1}' FROM boox_projection WHERE document_id='note';
 UPDATE boox_projection SET body=body||'{"parentUniqueId":"work"}',updated_at=now()-interval '1 day' WHERE document_id='note';
 UPDATE boox_blob_version SET created_at=now()-interval '1 day'`)
	check("boox_auto_allowed('note')")
	run := func(want bool) {
		t.Helper()
		got, e := s.AutoProcess(ctx, AutoConfig{Recognize: true}, MinutesConfig{})
		if e != nil || got != want {
			t.Fatal(got, e)
		}
	}
	run(true)
	check("EXISTS(SELECT 1 FROM boox_page_index WHERE state='queued' AND automatic)")
	exec("SELECT boox_auto_refresh()")
	run(false)
	exec("UPDATE boox_auto_policy SET folders=ARRAY['work']; SELECT boox_auto_refresh()")
	check("EXISTS(SELECT 1 FROM boox_page_index WHERE state='cancelled')")
	exec("UPDATE boox_projection SET body=body||'{\"title\":\"renamed\"}' WHERE document_id='work'")
	check("NOT boox_auto_allowed('note')")
}

func TestAutomaticFoldersProviderFencing(t *testing.T) {
	s := indexFixture(t)
	ctx := t.Context()
	s.RecognitionEnabled = true
	s.Actions = ActionsConfig{Enabled: true, Red: "task"}
	exec := func(q string) {
		t.Helper()
		if _, err := s.DB.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE boox_projection SET updated_at=now()-interval '1 day'; UPDATE boox_blob_version SET created_at=now()-interval '1 day';
 INSERT INTO alexandria_embedding_generation(id,endpoint,model,state) VALUES('emb','http://synthetic.invalid','test','active')`)
	if found, err := s.AutoProcess(ctx, AutoConfig{Recognize: true, Seed: time.Now().Add(-48 * time.Hour)}, MinutesConfig{}); !found || err != nil {
		t.Fatal(found, err)
	}
	o := &testOCR{hook: func() {
		exec("UPDATE boox_auto_policy SET mode='exclude',folders=ARRAY['']; SELECT boox_auto_refresh()")
	}}
	if found, err := s.ProcessPageIndex(ctx, o, ""); !found || err != nil || o.calls != 1 {
		t.Fatal(found, err, o.calls)
	}
	var ok bool
	check := func(q string) {
		t.Helper()
		if e := s.DB.QueryRowContext(ctx, "SELECT "+q).Scan(&ok); e != nil || !ok {
			t.Fatal(q, e)
		}
	}
	check("EXISTS(SELECT 1 FROM boox_page_index WHERE state='cancelled' AND text='')")
	if e := s.QueuePage(ctx, "note", 1); e != nil {
		t.Fatal(e)
	}
	o.hook = nil
	if found, err := s.ProcessPageIndex(ctx, o, ""); !found || err != nil || o.calls != 2 {
		t.Fatal(found, err, o.calls)
	}
	check("EXISTS(SELECT 1 FROM boox_page_index WHERE state='ready' AND text<>'')")
	check("NOT EXISTS(SELECT 1 FROM alexandria_embedding_work)")
	ink := []pageInk{{Color: "red", Hash: "synthetic", Newest: time.Now().Add(time.Hour)}}
	if n, e := s.noteInk(ctx, "note", "page", ink, false); n != 0 || e != nil {
		t.Fatal(n, e)
	}
	if n, e := s.noteInk(ctx, "note", "page", ink, true); n != 1 || e != nil {
		t.Fatal(n, e)
	}
	exec("UPDATE boox_auto_policy SET mode='all'; SELECT boox_auto_refresh()")
	check("EXISTS(SELECT 1 FROM alexandria_embedding_work)")
	exec("UPDATE boox_auto_policy SET mode='exclude'; SELECT boox_auto_refresh()")
	check("EXISTS(SELECT 1 FROM alexandria_note_action WHERE state='queued' AND NOT automatic)")
	check("EXISTS(SELECT 1 FROM alexandria_search_live WHERE notebook_id='note' AND body_text<>'')")
}

func TestAutomaticFoldersRecordingsAndManualMinutes(t *testing.T) {
	s := indexFixture(t)
	ctx := t.Context()
	s.RecognitionEnabled = true
	cfg := MinutesConfig{Enabled: true, Transcriber: "synthetic-whisper", Summarizer: "synthetic-llm", Identity: "t1"}
	exec := func(q string) {
		t.Helper()
		if _, e := s.DB.ExecContext(ctx, q); e != nil {
			t.Fatal(e)
		}
	}
	exec("UPDATE boox_auto_policy SET mode='exclude',folders=ARRAY['']; SELECT boox_auto_refresh()")
	putNoteBlob(t, s, "resource/data/rec.mp3", syntheticONY1(t, []byte("ID3 synthetic mp3 body")))
	putNoteBlob(t, s, "resource/pb/res#1", syntheticResource("res", "Standup", "rec.mp3", 1791928241345, 61000))
	exec("UPDATE boox_projection SET updated_at=now()-interval '1 day'; UPDATE boox_blob_version SET created_at=now()-interval '1 day'")
	run := func(want bool) {
		t.Helper()
		got, e := s.AutoProcess(ctx, AutoConfig{Summarize: true, Seed: time.Now().Add(-time.Hour)}, cfg)
		if e != nil || got != want {
			t.Fatal(got, e)
		}
	}
	run(false)
	exec("UPDATE boox_auto_policy SET mode='all'; SELECT boox_auto_refresh()")
	run(true)
	exec("UPDATE boox_auto_policy SET mode='exclude'; SELECT boox_auto_refresh()")
	check := func(state string, automatic bool) {
		t.Helper()
		for _, table := range []string{"alexandria_note_minutes", "alexandria_transcription", "boox_page_index"} {
			var ok bool
			if err := s.DB.QueryRowContext(ctx, "SELECT state=$1 AND automatic=$2 FROM "+table+" WHERE notebook_id='note'", state, automatic).Scan(&ok); err != nil || !ok {
				t.Fatal(table, state, err)
			}
		}
	}
	check("cancelled", true)
	n, err := s.notebookSnapshot(ctx, "note")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.RequestMinutes(ctx, "note", "e5dc3471-f301-4231-9f03-b70bbd92414a", n.Version, true, cfg); err != nil {
		t.Fatal(err)
	}
	check("queued", false)
}
