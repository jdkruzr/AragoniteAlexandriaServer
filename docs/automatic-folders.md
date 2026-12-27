# BOOX automatic processing folders

Settings → Automatic processing → Notebook folders controls automatic AI work
for native BOOX notebooks. The default is All folders. Switching modes does
not change the model configuration, global switches or summary delay.

Choose Only selected folders or All folders except selected folders. A checked
folder includes current and future descendants. Unfiled notebooks covers only
notes directly at the root. Use notebook skips for individual exceptions.
Counts describe folder membership before size limits, skips and provider
availability. Saved selections follow native IDs through renames and moves.
A missing selection is shown as unavailable. In selective modes an unresolved
parent chain waits for sync.

**Expanding coverage automatically schedules outstanding work**, including
older notebooks. This can incur provider charges. Existing completed work
is reused. The recognition page counts notebooks awaiting a historical pass,
which may wait for the relevant feature to be enabled, the quiet period,
or a size or skip restriction to be lifted. The ordinary job lists track work
once it has been queued. The historical pass respects the note action start
date.

Excluding a folder keeps existing results searchable. Editing the source can
still invalidate stale results. Requests already sent to a provider may be
billed even when their results are discarded. Native sync, previews, reading
annotations, and Alexandria Client notebooks are independent of this policy.

Manual requests, including bulk recognition, retries and semantic index
rebuilds, work across the folder boundary with their usual restrictions.
A manual page request does not authorize automatic follow-up actions. Use
Find Actions explicitly to interpret colored ink outside the selected folders.

## Operator checks

The policy is per library. Migration 0046 adds request origins and stores
per-notebook transitions. Installation alone schedules no history scan.
Changing the policy uses its own revision and the native write lock.
The previous server rejects an unknown schema version. For rollback after
migration, keep a build of the former app with the new migration embedded.
Only use that build while the policy is still All folders. It cannot enforce
selective processing.

Synthetic regression tests are named `TestAutomaticFolders*`. For the browser
check, run `TestRecognitionSizeBrowserFixture` with an empty private
`ALEXANDRIA_SIZE_BROWSER` directory, then run `node scripts/folders-browser.cjs`
with the same environment. Create the file `stop` in that directory to end
the fixture.

## 2026-12-27 qualification

Required PostgreSQL and SeaweedFS race suite passed in 56 packages, with
focused race checks for the folder tests including recording catch-up and
manual minutes. Go vet and ten Compose tests passed. Chrome checked the
synthetic tree, inheritance, counts and saved modes at 1440 and 412 pixels
in English and 390 pixels in Spanish. Selection changes and provider fencing
were tested with synthetic data only. Production verification kept the
default and did not submit any notebooks for processing.
