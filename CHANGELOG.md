# Changelog

## [v2026.12.27](https://github.com/jdkruzr/AragoniteAlexandriaServer/compare/v2026.11.30...v2026.12.27) — 2026-12-27

### Automatic processing by BOOX notebook folder

In **Settings → Automatic processing → Notebook folders**, choose all folders, only selected folders, or all folders except those selected. The rules cover automatic handwriting recognition, colored-ink tasks and events, audio transcription, meeting minutes, and semantic indexing.

- Selections include current and future subfolders and follow folders through renames. Unfiled notebooks have a separate checkbox.
- The picker shows how many notebooks a change will include. **Expanding coverage automatically processes outstanding work**, including older pages and recordings. Provider charges may apply.
- Manual and bulk requests still work across folder boundaries. Existing skips and size limits still apply. Excluding a folder keeps existing results searchable.
- The Recognition page shows coverage and pending backfill. Excluded notebooks link back to the settings. Radio buttons line up with the first line of each label, including on narrow screens.

### BOOX preview fixes

- Native Circle shapes now render with their stored bounds and transforms.
- A redundant anonymous line and its duplicate stroke index entry no longer block an entire page. The decoder still rejects unmatched records and differing point data.

**Known limitation:** OCR can generate repetitive text for drawings even when the preview renders correctly. Excluding a sketch folder prevents future automatic processing there. It leaves previously recognized text intact.

### Upgrade notes

Back up PostgreSQL and retain the previous app and configuration. Apply migration **0046** and refresh runtime grants using the management credentials before starting the new server. The default **All folders** preserves existing behavior and starts no historical backfill on upgrade.

The previous release rejects schema 46. Prepare a compatible rollback build or plan to restore the matching database backup and application together. A build without folder controls cannot enforce selective processing.

[Folder settings guide](https://github.com/jdkruzr/AragoniteAlexandriaServer/blob/v2026.12.27/docs/automatic-folders.md) · [Decoder details](https://github.com/jdkruzr/AragoniteAlexandriaServer/blob/v2026.12.27/docs/boox-decoding-and-recognition.md#2026-12-27--circle-and-duplicate-line-previews) · [Earlier releases](https://github.com/jdkruzr/AragoniteAlexandriaServer/releases)
