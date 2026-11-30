# CalDAV: The Record of Changes and the Wipe Brake

Added 2026-11-30 (migration 0045), after an incident on this deployment.

## What Happened

From 2026-11-24 to 2026-11-30 a third-party task app, newly connected over CalDAV,
did the same thing on every sync, about every ten minutes:

1. `MKCALENDAR` for a list of its own: 405.
2. `DELETE` on the task list itself: 500.
3. `DELETE` on every task it could see, one at a time: 204 each.
4. `MKCALENDAR` for another list: 405.

Thirty-eight tasks went to Deleted Tasks over six days, including tasks restored
seconds before and tasks made minutes before. Nothing was lost, because CalDAV
deletions are soft. But every CalDAV app signs in with the one account, the
server kept no record of CalDAV writes, and the app was only identified from the
reverse proxy's access log (method, path, status and User-Agent).

Two things on our side invited it. The go-webdav library answers `OPTIONS` on a
list with `DELETE` and `MKCOL` among the allowed methods, and a `DELETE` on the
list fell through to "invalid path" and a 500.

## What Changed

**Lists are fixed.** `DELETE` and `MKCOL` on a list or the calendar home answer
403, and `OPTIONS` no longer offers them (`caldav.CollectionGuard`).

**Every write is recorded.** `caldav.RecordWrites` writes one row to
`alexandria_dav_change` for each `PUT`, `DELETE`, `MKCALENDAR`, `MKCOL`, `MOVE`
or `COPY`, allowed or refused: the app's name, its User-Agent, the method, the
list, the task or event id and the answer. No titles and no bodies. Rows are
kept for 90 days. Each write is also one `caldav write` log line.

- Deleted Tasks and Deleted Events say "Deleted by {app}" where an app did it
  (the record's time must sit within ten seconds of the item's last change, so
  a later deletion in the browser isn't credited to the app).
- Settings → Calendar & tasks lists the latest fifty changes.

**An app that sets about emptying a list is stopped.** `caldav.Brake` refuses an
app's deletions of tasks or events (403, recorded as blocked) once either holds:

- it asked to delete a list itself in the last hour; or
- it deleted ten of a list's items inside ten minutes and has deleted more than
  is left (so over half the list).

Once refused it stays refused while it keeps trying, and for a day after its
last try. Reads and writes other than deletion are untouched.

Today then shows a notice for the app, with three answers:

| Answer | Effect |
|---|---|
| Restore them | Restores the tasks that app deleted in the last day. |
| Keep blocking | Refuses all its deletions until lifted under Settings. Hides the notice. |
| Let it delete for an hour | No brake for one hour. Afterwards the app is judged again, only by what it does from then on. |

There is no standing exemption: a clean-up the owner means is approved each time.
The owner's answers are kept in the `caldav_app_rules` setting.

## Limits

- An app is the name at the head of its User-Agent, without the version
  (`caldav.AppName`). That is the app's own word. The brake guards against an app
  that misbehaves, not against one that lies, and two apps that send the same
  name are one app to it.
- If the brake can't decide (the database failed), the deletion goes ahead and a
  warning is logged. What is deleted can be restored; an app locked out by a
  fault here could not be.
- An app can still delete up to ten items before the second rule applies, and
  any number below half the list over a longer time.
- The notice restores tasks. Events an app deleted are restored from Deleted
  Events by hand.
- Per-app CalDAV passwords, which would let one app be cut off for certain, are
  not built (see `remaining-steps.md`).
