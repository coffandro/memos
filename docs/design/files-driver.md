# Files Driver Design

Status: Unreleased

Date: 2026-12-09

Related: [Memos Export Format](memos-export-format.md)

## Summary

The `files` driver keeps every memo as a Markdown note in a folder, so the notes stay readable and editable by other tools, such as
Obsidian, a text editor, or a sync service. Memo metadata sits in each note's YAML frontmatter by default. It can instead sit in one
JSON file in the folder, or only in the database.

```bash
memos --driver files --data ~/memos --dsn ~/Notes --files-metadata frontmatter
```

`--dsn` names the notes folder (default `<data>/notes`). `--files-metadata` is `frontmatter`, `json`, or `db`; `MEMOS_FILES_METADATA`
sets it too.

## Goals

- A memo's content and metadata survive in plain files when Memos is not running.
- Edits made outside Memos show up in Memos: edited, new, moved, and deleted notes.
- Every Memos feature keeps working: filters, search, Spaces, sharing, attachments, reactions, comments.

## Non-goals

- Keeping users, settings, attachments, reactions, or relations in files.
- Live push of outside edits to open clients. Edits are picked up on the next read.
- Several Memos instances on one folder.

## Design

The driver wraps the SQLite driver and overrides the memo methods. Its SQLite database, `memos_files.db` in the data directory, holds
the shared schema, migrated like any SQLite instance, and indexes the memos so filters and access checks stay SQL. The profile reports
`SQLDriver() == "sqlite"`, which picks the SQLite migrations, seed, and filter dialect.

The driver's own `memo_file` table maps a memo to its note path and records the note's fingerprint, a hash of all the note says (the
file, plus its JSON entry in `json` mode), as the driver last read or wrote it. It is created by the driver, not by a migration,
because no other driver has it.

### Note format

Memos names a note after the memo's first non-empty line. It drops heading, list, task, and quote markers, link targets, emphasis,
and `#tags`, and replaces characters that file systems refuse or that break Obsidian links (`\ / : * ? " < > | # ^ [ ]`). The name is
cut to 60 characters. Leading dots, trailing dots and spaces, and Windows device names are removed. When nothing is left, the UID is
used. A taken name gets a number: `Plan.md`, `Plan 2.md`.

While a note keeps the name Memos gave it, the note is renamed when its first line changes, whether in Memos or outside it. `memo_file`
records this as `auto_name`. A note renamed or moved outside Memos keeps its name for good. Notes may live in subfolders. A note is
renamed within its own folder. Dot files and dot folders (`.obsidian`, `.memos`, `.trash`) are skipped.

```markdown
---
uid: q8GZk2bLxTbJ
creator: frida
created: 2026-12-09T10:00:00Z
updated: 2026-12-09T10:05:00Z
visibility: PRIVATE
pinned: true
archived: true
space: team
parent: Hc3vY7Lw
location:
  placeholder: Oslo
  latitude: 59.91
  longitude: 10.75
aliases: [Groceries]
---
Milk #errand
```

The driver owns `uid`, `creator`, `created`, `updated`, `visibility`, `pinned`, `archived`, `space`, `parent`, and `location`. It writes
them first and omits false and empty values. Other keys stay as they were, in their order. Tags are not written: Memos and Obsidian
both read `#tags` from the content, and a `tags` key belongs to the user. `creator`, `space`, and `parent` are read only when a note
becomes a new memo. Dates are written as UTC RFC 3339. Plain dates, local date-times, and Unix seconds are accepted when read.

In `json` mode the note is the content alone, and `.memos/metadata.json` maps note paths to the same fields. In `db` mode the note is
the content alone.

### Sync

- Writes through the driver change the database, then write the affected notes, under one lock. A note that cannot be written is
  retried on the next sync. The request still succeeds, because the database already holds the change.
- Reads scan the folder at most every three seconds and import notes whose size or modification time changed. The first read after
  start runs a full sync, which also writes every memo whose note is missing or out of date. That covers moving an existing SQLite
  instance (copy its database to `memos_files.db`) and changes migrations make.
- An edited note updates its memo. An edit to the content recomputes tags and properties. `updated` comes from the note, or from the
  file's modification time when the note left it unchanged.
- A new note becomes a memo owned by its `creator`, or by the first administrator. Its UID is its `uid`, else its file name if that is
  a valid UID, else a generated one. Memos then writes the metadata into the note.
- A moved note keeps its memo. It is matched by `uid`, or by content where notes carry no UID.
- A copy of a note gets a UID of its own.
- A deleted note deletes its memo. Attachments are kept, unbound, and comments stay as memos. If every note is gone, nothing is
  deleted: that looks like an unmounted folder.
- A note edited outside Memos since the driver last saw it, and then changed in Memos before a sync, is copied to
  `.memos/conflicts/` before Memos overwrites it.
- A note whose frontmatter cannot be parsed is left untouched and logged until it is fixed.

## Trade-offs

- `json` mode rewrites the whole metadata file on each change. That suits folders of up to some ten thousand notes.
- A username changed through a transactional path (`UpdateUserTx`) reaches the notes on the next full sync, at restart.
- Demo mode stays SQLite only.

## Verification

```bash
go test -race ./store/db/files/
DRIVER=files go test ./store/test/...                      # shared store suite, frontmatter
DRIVER=files FILES_METADATA=json go test ./store/test/...
DRIVER=files FILES_METADATA=db go test ./store/test/...
```
