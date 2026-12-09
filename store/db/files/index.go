package files

import (
	"context"

	"github.com/pkg/errors"
)

// The memo_file table belongs to this driver alone and lives in its index
// database beside the shared SQLite schema. It records which note holds each
// memo and what the note looked like when the driver last read or wrote it.
const createIndexTableStmt = `CREATE TABLE IF NOT EXISTS memo_file (
	memo_id INTEGER NOT NULL PRIMARY KEY,
	path TEXT NOT NULL UNIQUE,
	fingerprint TEXT NOT NULL,
	content_hash TEXT NOT NULL,
	mod_ns INTEGER NOT NULL DEFAULT 0,
	size INTEGER NOT NULL DEFAULT 0,
	auto_name INTEGER NOT NULL DEFAULT 0
)`

type indexEntry struct {
	MemoID      int32
	Path        string
	Fingerprint string
	ContentHash string
	Stat        fileStat
	// AutoName is set while the note has the name Memos gave it, so the name
	// follows the memo's first line. Renaming the note clears it.
	AutoName bool
}

const indexColumns = "memo_id, path, fingerprint, content_hash, mod_ns, size, auto_name"

type rowScanner interface {
	Scan(dest ...any) error
}

func scanIndexEntry(row rowScanner) (*indexEntry, error) {
	e := &indexEntry{}
	err := row.Scan(&e.MemoID, &e.Path, &e.Fingerprint, &e.ContentHash, &e.Stat.ModNs, &e.Stat.Size, &e.AutoName)
	return e, err
}

func (d *DB) ensureIndexTable(ctx context.Context) error {
	if _, err := d.db.ExecContext(ctx, createIndexTableStmt); err != nil {
		return errors.Wrap(err, "failed to create memo_file table")
	}
	return nil
}

func (d *DB) loadIndex(ctx context.Context) (map[int32]*indexEntry, error) {
	rows, err := d.db.QueryContext(ctx, "SELECT "+indexColumns+" FROM memo_file")
	if err != nil {
		return nil, errors.Wrap(err, "failed to read memo_file")
	}
	defer rows.Close()
	index := map[int32]*indexEntry{}
	for rows.Next() {
		e, err := scanIndexEntry(rows)
		if err != nil {
			return nil, errors.Wrap(err, "failed to scan memo_file")
		}
		index[e.MemoID] = e
	}
	return index, errors.Wrap(rows.Err(), "failed to read memo_file")
}

func (d *DB) loadIndexEntries(ctx context.Context, ids []int32) (map[int32]*indexEntry, error) {
	index := map[int32]*indexEntry{}
	for _, id := range ids {
		e, err := scanIndexEntry(d.db.QueryRowContext(ctx, "SELECT "+indexColumns+" FROM memo_file WHERE memo_id = ?", id))
		if err == nil {
			index[id] = e
		} else if !isNoRows(err) {
			return nil, errors.Wrap(err, "failed to read memo_file")
		}
	}
	return index, nil
}

func (d *DB) putIndex(ctx context.Context, e *indexEntry) error {
	if _, err := d.db.ExecContext(ctx, "DELETE FROM memo_file WHERE path = ? AND memo_id != ?", e.Path, e.MemoID); err != nil {
		return errors.Wrap(err, "failed to free memo_file path")
	}
	if _, err := d.db.ExecContext(ctx, `INSERT INTO memo_file (`+indexColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(memo_id) DO UPDATE SET path = excluded.path, fingerprint = excluded.fingerprint,
			content_hash = excluded.content_hash, mod_ns = excluded.mod_ns, size = excluded.size, auto_name = excluded.auto_name`,
		e.MemoID, e.Path, e.Fingerprint, e.ContentHash, e.Stat.ModNs, e.Stat.Size, e.AutoName); err != nil {
		return errors.Wrap(err, "failed to write memo_file")
	}
	return nil
}

func (d *DB) deleteIndex(ctx context.Context, memoID int32) error {
	if _, err := d.db.ExecContext(ctx, "DELETE FROM memo_file WHERE memo_id = ?", memoID); err != nil {
		return errors.Wrap(err, "failed to delete memo_file")
	}
	return nil
}

// listOrphanEntries lists notes whose memo is gone from the database.
func (d *DB) listOrphanEntries(ctx context.Context) ([]*indexEntry, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT `+indexColumns+` FROM memo_file
		WHERE NOT EXISTS (SELECT 1 FROM memo WHERE memo.id = memo_file.memo_id)`)
	if err != nil {
		return nil, errors.Wrap(err, "failed to list orphan notes")
	}
	defer rows.Close()
	var entries []*indexEntry
	for rows.Next() {
		e, err := scanIndexEntry(rows)
		if err != nil {
			return nil, errors.Wrap(err, "failed to scan orphan note")
		}
		entries = append(entries, e)
	}
	return entries, errors.Wrap(rows.Err(), "failed to list orphan notes")
}

// listUnindexedMemoIDs lists memos that have no note yet.
func (d *DB) listUnindexedMemoIDs(ctx context.Context) ([]int32, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT id FROM memo
		WHERE NOT EXISTS (SELECT 1 FROM memo_file WHERE memo_file.memo_id = memo.id) ORDER BY id`)
	if err != nil {
		return nil, errors.Wrap(err, "failed to list memos without notes")
	}
	defer rows.Close()
	var ids []int32
	for rows.Next() {
		var id int32
		if err := rows.Scan(&id); err != nil {
			return nil, errors.Wrap(err, "failed to scan memo id")
		}
		ids = append(ids, id)
	}
	return ids, errors.Wrap(rows.Err(), "failed to list memos without notes")
}

// deleteMemoRows deletes a memo whose note was deleted outside Memos. Its
// attachments are kept, unbound, so no uploaded file is lost; its comments stay
// as memos of their own. It returns the comments, whose notes name the parent.
func (d *DB) deleteMemoRows(ctx context.Context, memoID int32) ([]int32, error) {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, errors.Wrap(err, "failed to begin memo delete")
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, "SELECT memo_id FROM memo_relation WHERE related_memo_id = ? AND type = 'COMMENT'", memoID)
	if err != nil {
		return nil, errors.Wrap(err, "failed to list memo comments")
	}
	var comments []int32
	for rows.Next() {
		var id int32
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, errors.Wrap(err, "failed to scan memo comment")
		}
		comments = append(comments, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, errors.Wrap(err, "failed to list memo comments")
	}

	for _, stmt := range []string{
		"UPDATE attachment SET memo_id = NULL WHERE memo_id = ?",
		"DELETE FROM reaction WHERE memo_id = ?",
		"DELETE FROM memo_share WHERE memo_id = ?",
		"DELETE FROM memo_relation WHERE memo_id = ?1 OR related_memo_id = ?1",
		"DELETE FROM memo_embedding WHERE memo_id = ?",
		"DELETE FROM memo_file WHERE memo_id = ?",
		"DELETE FROM memo WHERE id = ?",
	} {
		if _, err := tx.ExecContext(ctx, stmt, memoID); err != nil {
			return nil, errors.Wrapf(err, "failed to delete memo: %s", stmt)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, errors.Wrap(err, "failed to commit memo delete")
	}
	return comments, nil
}
