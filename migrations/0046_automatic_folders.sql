-- Automatic AI scope is independent of model configuration and manual skips.
CREATE TABLE boox_auto_policy (
 singleton boolean PRIMARY KEY DEFAULT true CHECK(singleton),
 mode text NOT NULL DEFAULT 'all' CHECK(mode IN ('all','include','exclude')),
 folders text[] NOT NULL DEFAULT '{}', revision bigint NOT NULL DEFAULT 1
);
INSERT INTO boox_auto_policy DEFAULT VALUES;
CREATE TABLE boox_auto_scope (
 notebook_id text PRIMARY KEY, allowed boolean NOT NULL,
 ticket bigint NOT NULL DEFAULT 0,next_at timestamptz NOT NULL DEFAULT now(),
 pages boolean NOT NULL DEFAULT false, recordings boolean NOT NULL DEFAULT false
);
ALTER TABLE boox_page_index ADD COLUMN automatic boolean NOT NULL DEFAULT false;
ALTER TABLE alexandria_note_action ADD COLUMN automatic boolean NOT NULL DEFAULT false;
ALTER TABLE alexandria_transcription ADD COLUMN automatic boolean NOT NULL DEFAULT false;
ALTER TABLE alexandria_note_minutes ADD COLUMN automatic boolean NOT NULL DEFAULT false;
ALTER TABLE alexandria_embedding_work ADD COLUMN automatic boolean NOT NULL DEFAULT false;
ALTER TABLE alexandria_embedding_work ALTER COLUMN automatic SET DEFAULT true;
ALTER TABLE alexandria_note_action DROP CONSTRAINT alexandria_note_action_state_check,
 ADD CHECK(state IN ('queued','processing','ready','failed','cancelled'));
ALTER TABLE alexandria_transcription DROP CONSTRAINT alexandria_transcription_state_check,
 ADD CHECK(state IN ('queued','processing','ready','failed','cancelled'));

-- Empty string denotes only notebooks directly at the root.
CREATE FUNCTION boox_auto_match(nid text, policy text, selected text[]) RETURNS boolean
LANGUAGE plpgsql STABLE AS $$
DECLARE parent text; owner_id text; seen text[]:='{}'; matched boolean:=false;
BEGIN
 IF policy='all' THEN RETURN true; END IF;
 SELECT coalesce(body->>'parentUniqueId',''),native_uid INTO parent,owner_id FROM boox_search_notebooks WHERE document_id=nid;
 IF NOT FOUND THEN RETURN false; END IF;
 IF parent='' THEN matched:=''=ANY(selected); END IF;
 WHILE parent<>'' LOOP
  IF parent=ANY(seen) OR cardinality(seen)>=64 THEN RETURN false; END IF;
  seen:=array_append(seen,parent);
  matched:=matched OR parent=ANY(selected);
  SELECT coalesce(body->>'parentUniqueId','') INTO parent FROM boox_projection
   WHERE document_id=parent AND native_uid IS NOT DISTINCT FROM owner_id AND domain='notebook'
    AND body->>'type'='0' AND body->>'status'='1' AND body->>'uniqueId'=document_id
    AND NOT body ? 'commitType';
  IF NOT FOUND THEN RETURN false; END IF;
 END LOOP;
 RETURN matched=(policy='include');
END $$;

CREATE FUNCTION boox_auto_allowed(nid text) RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT mode='all' OR coalesce((SELECT allowed FROM boox_auto_scope WHERE notebook_id=nid),false)
 FROM boox_auto_policy
$$;

-- Reconcile only transitions. An absent row on first selection was previously
-- eligible, so narrowing the default never initiates a historical sweep.
CREATE FUNCTION boox_auto_refresh(target text DEFAULT NULL) RETURNS void LANGUAGE plpgsql AS $$
DECLARE r record;
BEGIN
 FOR r IN
  WITH eligible AS MATERIALIZED (
   SELECT n.document_id,boox_auto_match(n.document_id,p.mode,p.folders) ok
   FROM boox_search_notebooks n CROSS JOIN boox_auto_policy p
   WHERE target IS NULL OR n.document_id=target)
  INSERT INTO boox_auto_scope AS s(notebook_id,allowed)
   SELECT document_id,ok FROM eligible ORDER BY document_id
   ON CONFLICT(notebook_id) DO UPDATE SET allowed=excluded.allowed,
    ticket=s.ticket+1,next_at=now(),pages=excluded.allowed,recordings=excluded.allowed AND EXISTS(SELECT 1 FROM boox_projection n JOIN boox_blob_live l
    ON l.native_key>=(n.native_uid||'/note/'||n.document_id||'/resource/data/') COLLATE "C"
    AND l.native_key<(n.native_uid||'/note/'||n.document_id||'/resource/data0') COLLATE "C"
    WHERE n.document_id=s.notebook_id AND lower(right(l.native_key,4)) IN ('.mp3','.pcm')) WHERE s.allowed<>excluded.allowed
   RETURNING notebook_id,allowed,pages
 LOOP
  IF NOT r.allowed THEN
   UPDATE boox_page_index SET state='cancelled',detail='Automatic processing excluded by folder.',
    lease_token='',lease_until=NULL,updated_at=now()
    WHERE notebook_id=r.notebook_id AND automatic AND state IN ('queued','processing');
   UPDATE alexandria_note_minutes SET state='cancelled',lease_token='',lease_until=NULL,
    detail='Automatic processing excluded by folder.',updated_at=now()
    WHERE source='boox' AND notebook_id=r.notebook_id AND automatic AND state IN ('queued','processing');
   UPDATE alexandria_transcription SET state='cancelled',detail='Automatic processing excluded by folder.',lease_token='',lease_until=NULL WHERE source='boox' AND notebook_id=r.notebook_id AND automatic AND state IN ('queued','processing');
   UPDATE alexandria_note_action SET state='cancelled',detail='Automatic processing excluded by folder.',lease_token='',lease_until=NULL WHERE source='boox' AND notebook_id=r.notebook_id AND automatic AND state IN ('queued','processing');
   DELETE FROM alexandria_embedding_work w USING alexandria_note_content c
    WHERE w.automatic AND (c.note_key,c.page)=(w.note_key,w.page) AND c.source_document_id=r.notebook_id AND c.source IN ('boox-page','boox-minutes');
  ELSIF r.pages THEN
   UPDATE alexandria_note_action SET state='queued',detail='',next_at=now()
    WHERE source='boox' AND notebook_id=r.notebook_id AND automatic AND state='cancelled';
   INSERT INTO alexandria_embedding_work(generation,note_key,page)
    SELECT g.id,c.note_key,c.page FROM alexandria_note_content c CROSS JOIN alexandria_embedding_generation g
    WHERE c.source_document_id=r.notebook_id AND c.source IN ('boox-page','boox-minutes') AND g.state IN ('active','building')
    AND NOT EXISTS(SELECT 1 FROM alexandria_embedding_vectors v WHERE (v.generation,v.note_key,v.page,v.body_hash)=(g.id,c.note_key,c.page,md5(c.body_text)))
    ON CONFLICT DO NOTHING;
  END IF;
 END LOOP;
END $$;

CREATE FUNCTION boox_auto_tree_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF coalesce(NEW.domain,OLD.domain)<>'notebook' THEN RETURN NULL; END IF;
 IF TG_OP='UPDATE' AND (OLD.body->>'parentUniqueId',OLD.body->>'status',OLD.body->>'type',OLD.body->>'uniqueId',OLD.body ? 'commitType')
 IS NOT DISTINCT FROM (NEW.body->>'parentUniqueId',NEW.body->>'status',NEW.body->>'type',NEW.body->>'uniqueId',NEW.body ? 'commitType') THEN RETURN NULL; END IF;
 IF TG_OP='DELETE' OR NEW.body->>'status'='0' THEN DELETE FROM boox_auto_scope WHERE notebook_id=coalesce(NEW.document_id,OLD.document_id); END IF;
 IF (SELECT mode='all' FROM boox_auto_policy) THEN RETURN NULL; END IF;
 IF coalesce(NEW.body->>'type',OLD.body->>'type')='0' THEN PERFORM boox_auto_refresh();
 ELSIF TG_OP<>'DELETE' THEN PERFORM boox_auto_refresh(NEW.document_id); END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER aa_auto_tree AFTER INSERT OR UPDATE OR DELETE ON boox_projection FOR EACH ROW EXECUTE FUNCTION boox_auto_tree_change();

CREATE FUNCTION boox_auto_embedding() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.automatic AND EXISTS(SELECT 1 FROM alexandria_note_content WHERE (note_key,page)=(NEW.note_key,NEW.page)
  AND source IN ('boox-page','boox-minutes') AND NOT boox_auto_allowed(source_document_id)) THEN
  DELETE FROM alexandria_embedding_vectors WHERE (generation,note_key,page)=(NEW.generation,NEW.note_key,NEW.page);
  RETURN NULL;
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER auto_embedding BEFORE INSERT ON alexandria_embedding_work FOR EACH ROW EXECUTE FUNCTION boox_auto_embedding();
CREATE OR REPLACE FUNCTION boox_invalidate_page_index() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE nid text; skip boolean; restored boolean;
BEGIN
 IF TG_TABLE_NAME='boox_projection' THEN
  IF TG_OP='UPDATE' AND OLD.domain=NEW.domain AND OLD.document_id=NEW.document_id
   AND (OLD.body - '_rev' - '_revisions' - 'updatedAt' - 'parentUniqueId') = (NEW.body - '_rev' - '_revisions' - 'updatedAt' - 'parentUniqueId') THEN
   RETURN NULL;
  END IF;
  IF TG_OP='DELETE' THEN nid:=OLD.document_id; ELSE nid:=NEW.document_id; END IF;
 ELSE
  IF TG_OP='UPDATE' AND OLD.native_key=NEW.native_key AND (OLD.version_id=NEW.version_id OR
   (SELECT o.sha256=n.sha256 AND NOT n.deleted AND NOT o.deleted FROM boox_blob_version o, boox_blob_version n WHERE o.id=OLD.version_id AND n.id=NEW.version_id)) THEN
   RETURN NULL;
  END IF;
  IF TG_OP='DELETE' THEN nid:=split_part(OLD.native_key,'/',3); ELSE nid:=split_part(NEW.native_key,'/',3); END IF;
 END IF;
 IF boox_recognition_notebook_deleted(nid) THEN
  PERFORM boox_cancel_deleted_recognition(nid);
  RETURN NULL;
 END IF;
 restored:=EXISTS(SELECT 1 FROM boox_projection WHERE document_id=nid
  AND domain='notebook' AND body->>'type'='1' AND body->>'uniqueId'=document_id
  AND NOT body ? 'commitType' AND body->>'status'='1');
 skip:=EXISTS(SELECT 1 FROM alexandria_recognition_skip WHERE source='boox' AND notebook_id=nid);
 UPDATE boox_page_index SET state=CASE
  WHEN state IN ('paused','skipped') THEN state
  WHEN state='cancelled' AND (detail<>'Notebook was deleted; recognition cancelled.' OR NOT restored) THEN state
  WHEN NOT boox_auto_allowed(nid) AND NOT skip THEN 'cancelled'
  WHEN skip THEN 'skipped' ELSE 'queued' END,
 automatic=true,request_version=request_version+1,lease_token='',lease_until=NULL,next_at=now()+interval '10 seconds',attempts=0,
 text='',detail=CASE
  WHEN state IN ('paused','skipped') THEN detail
  WHEN state='cancelled' AND (detail<>'Notebook was deleted; recognition cancelled.' OR NOT restored) THEN detail
  WHEN NOT boox_auto_allowed(nid) AND NOT skip THEN 'Automatic processing excluded by folder.'
  WHEN skip THEN 'Notebook is skipped in recognition.' ELSE 'Source changed; recognition result invalidated.' END,
 updated_at=now() WHERE notebook_id=nid;
 RETURN NULL;
END $$;
