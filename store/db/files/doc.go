// Package files implements the files store driver: every memo is a Markdown
// note in a folder, readable and editable by other tools such as Obsidian.
//
// The driver wraps the SQLite driver. Its database, memos_files.db in the data
// directory, holds everything but the notes (users, settings, Spaces,
// attachments, reactions, relations) and indexes the memos, so filters, search,
// and access checks run in SQL as they do for SQLite. The memo_file table maps
// each memo to its note and records the note's fingerprint, a hash of all it
// says, as the driver last read or wrote it.
//
// Memo metadata lives in one of three places, chosen by Profile.FilesMetadata:
//
//   - frontmatter (default): YAML frontmatter in the note. Keys the driver does
//     not own (tags, aliases, ...) are kept when it rewrites the note.
//   - json: the note holds only the content; metadata is in .memos/metadata.json.
//   - db: the note holds only the content; metadata is only in the database.
//
// A note is named after its memo's first line, cleaned of Markdown, #tags,
// and characters file systems or Obsidian links refuse, or after the memo's
// UID when that leaves nothing; a taken name is numbered ("Plan 2.md"). While a
// note keeps the name Memos gave it, the name follows the first line; a note
// renamed or moved outside Memos keeps its name.
//
// Changes made through the driver are written to the notes at once. Changes
// made to the notes are picked up when memos are read, at most every few
// seconds: an edited note updates its memo, a new note becomes a memo, a moved
// note keeps its memo, and a deleted note deletes its memo, unless every note is
// gone, which looks like an unmounted folder. A note edited outside at the same
// moment as in Memos is copied to .memos/conflicts before it is overwritten.
package files
