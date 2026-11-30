-- Changes apps made over CalDAV: which app (by its User-Agent), which method,
-- which task or event, and what it was answered. Every app signs in with the
-- same account, so without this a deletion can't be traced to the app that
-- made it. No titles or bodies are kept. Kept for 90 days.
CREATE TABLE alexandria_dav_change (
  id bigserial PRIMARY KEY,
  at timestamptz NOT NULL DEFAULT now(),
  client text NOT NULL DEFAULT '',
  agent text NOT NULL DEFAULT '',
  method text NOT NULL,
  collection text NOT NULL DEFAULT '',
  object_id text NOT NULL DEFAULT '',
  status integer NOT NULL,
  blocked boolean NOT NULL DEFAULT false
);
CREATE INDEX alexandria_dav_change_at ON alexandria_dav_change(at);
CREATE INDEX alexandria_dav_change_object ON alexandria_dav_change(object_id, at);
CREATE INDEX alexandria_dav_change_client ON alexandria_dav_change(client, at);
