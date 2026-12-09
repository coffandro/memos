package files

import (
	"context"
	"database/sql"
	stderrors "errors"
	"log/slog"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/lithammer/shortuuid/v4"
	"github.com/pkg/errors"
	"google.golang.org/protobuf/proto"

	"github.com/usememos/memos/internal/identifier"
	"github.com/usememos/memos/internal/profile"
	storepb "github.com/usememos/memos/proto/gen/store"
	"github.com/usememos/memos/store"
)

func isNoRows(err error) bool {
	return errors.Is(err, sql.ErrNoRows)
}

func isValidVisibility(v store.Visibility) bool {
	switch v {
	case store.Public, store.Protected, store.Private, store.SpaceAudience:
		return true
	}
	return false
}

// lookups resolves the names notes use for users and spaces, caching them for
// one sync or export pass.
type lookups struct {
	d           *DB
	usernames   map[int32]string
	userIDs     map[string]*int32
	spaceUIDs   map[int32]string
	spaceIDs    map[string]*int32
	owner       *int32
	ownerLoaded bool
}

func (d *DB) newLookups() *lookups {
	return &lookups{d: d, usernames: map[int32]string{}, userIDs: map[string]*int32{}, spaceUIDs: map[int32]string{}, spaceIDs: map[string]*int32{}}
}

func (l *lookups) username(ctx context.Context, id int32) (string, error) {
	if name, ok := l.usernames[id]; ok {
		return name, nil
	}
	users, err := l.d.Driver.ListUsers(ctx, &store.FindUser{ID: &id})
	if err != nil {
		return "", err
	}
	name := ""
	if len(users) > 0 {
		name = users[0].Username
	}
	l.usernames[id] = name
	return name, nil
}

func (l *lookups) userID(ctx context.Context, username string) (*int32, error) {
	if id, ok := l.userIDs[username]; ok {
		return id, nil
	}
	users, err := l.d.Driver.ListUsers(ctx, &store.FindUser{Username: &username})
	if err != nil {
		return nil, err
	}
	var id *int32
	if len(users) > 0 {
		id = &users[0].ID
	}
	l.userIDs[username] = id
	return id, nil
}

// defaultOwner is who owns a note that names no known creator: the first
// active administrator, or nil while the instance has none.
func (l *lookups) defaultOwner(ctx context.Context) (*int32, error) {
	if l.ownerLoaded {
		return l.owner, nil
	}
	role, normal := store.RoleAdmin, store.Normal
	users, err := l.d.Driver.ListUsers(ctx, &store.FindUser{Role: &role, RowStatus: &normal})
	if err != nil {
		return nil, err
	}
	for _, user := range users {
		if l.owner == nil || user.ID < *l.owner {
			id := user.ID
			l.owner = &id
		}
	}
	l.ownerLoaded = true
	return l.owner, nil
}

func (l *lookups) spaceUID(ctx context.Context, id int32) (string, error) {
	if uid, ok := l.spaceUIDs[id]; ok {
		return uid, nil
	}
	spaces, err := l.d.Driver.ListSpaces(ctx, &store.FindSpace{ID: &id})
	if err != nil {
		return "", err
	}
	uid := ""
	if len(spaces) > 0 {
		uid = spaces[0].UID
	}
	l.spaceUIDs[id] = uid
	return uid, nil
}

func (l *lookups) spaceID(ctx context.Context, uid string) (*int32, error) {
	if id, ok := l.spaceIDs[uid]; ok {
		return id, nil
	}
	spaces, err := l.d.Driver.ListSpaces(ctx, &store.FindSpace{UID: &uid})
	if err != nil {
		return nil, err
	}
	var id *int32
	if len(spaces) > 0 {
		id = &spaces[0].ID
	}
	l.spaceIDs[uid] = id
	return id, nil
}

// metaOf describes a memo the way notes carry it.
func (l *lookups) metaOf(ctx context.Context, memo *store.Memo) (*noteMeta, error) {
	meta := &noteMeta{
		UID:        memo.UID,
		Created:    time.Unix(memo.CreatedTs, 0).UTC(),
		Updated:    time.Unix(memo.UpdatedTs, 0).UTC(),
		Visibility: string(memo.Visibility),
		Pinned:     memo.Pinned,
		Archived:   memo.RowStatus == store.Archived,
	}
	var err error
	if meta.Creator, err = l.username(ctx, memo.CreatorID); err != nil {
		return nil, err
	}
	if memo.SpaceID != nil {
		if meta.Space, err = l.spaceUID(ctx, *memo.SpaceID); err != nil {
			return nil, err
		}
	}
	if memo.ParentUID != nil {
		meta.Parent = *memo.ParentUID
	}
	if location := memo.Payload.GetLocation(); location != nil {
		meta.Location = &noteLocation{Placeholder: location.Placeholder, Latitude: location.Latitude, Longitude: location.Longitude}
	}
	return meta, nil
}

// exportIDs writes the notes of the given memos after a change made through
// the driver. A note that cannot be written is retried on the next sync.
func (d *DB) exportIDs(ctx context.Context, ids ...int32) {
	ids = slices.DeleteFunc(ids, func(id int32) bool { return id <= 0 })
	if len(ids) == 0 {
		return
	}
	ctx = context.WithoutCancel(ctx)
	if err := d.exportMemos(ctx, ids, true); err != nil {
		slog.Error("files driver: failed to write notes; retrying on next sync", slog.Any("memoIDs", ids), slog.String("error", err.Error()))
		for _, id := range ids {
			d.dirty[id] = struct{}{}
		}
	}
	if err := d.vault.flushMeta(); err != nil {
		slog.Error("files driver: failed to write metadata file", slog.String("error", err.Error()))
	}
}

// exportMemos writes the notes of the given memos, or of every memo when ids
// is nil. A note edited outside Memos since the driver last saw it is copied to
// .memos/conflicts before it is overwritten. Unless interactive, a note whose
// frontmatter cannot be read is left alone.
func (d *DB) exportMemos(ctx context.Context, ids []int32, interactive bool) error {
	find := &store.FindMemo{}
	var index map[int32]*indexEntry
	var err error
	if ids != nil {
		find.IDList = ids
		index, err = d.loadIndexEntries(ctx, ids)
	} else {
		index, err = d.loadIndex(ctx)
	}
	if err != nil {
		return err
	}
	memos, err := d.Driver.ListMemos(ctx, find)
	if err != nil {
		return errors.Wrap(err, "failed to list memos")
	}
	taken := map[string]bool{}
	for _, e := range index {
		taken[e.Path] = true
	}
	l := d.newLookups()
	var errs []error
	for _, memo := range memos {
		if err := d.exportMemo(ctx, memo, index[memo.ID], l, taken, interactive); err != nil {
			errs = append(errs, errors.Wrapf(err, "memo %d", memo.ID))
			continue
		}
		delete(d.dirty, memo.ID)
	}
	return stderrors.Join(errs...)
}

func (d *DB) exportMemo(ctx context.Context, memo *store.Memo, entry *indexEntry, l *lookups, taken map[string]bool, interactive bool) error {
	meta, err := l.metaOf(ctx, memo)
	if err != nil {
		return err
	}
	n := &note{Meta: meta, Content: memo.Content}
	if d.vault.mode == profile.FilesMetadataDB {
		n.Meta = nil
	}

	rel := ""
	diskFingerprint := ""
	var diskStat fileStat
	if entry != nil {
		rel = entry.Path
		existing, fp, stat, err := d.vault.load(rel)
		switch {
		case err == nil:
			n.Extra = existing.Extra
			diskFingerprint, diskStat = fp, stat
			if fp != entry.Fingerprint {
				if err := d.keepConflict(rel); err != nil {
					return err
				}
			}
		case errors.Is(err, errBadFrontmatter):
			if !interactive {
				slog.Warn("files driver: leaving note with unreadable frontmatter alone", slog.String("path", rel), slog.String("error", err.Error()))
				return nil
			}
			if err := d.keepConflict(rel); err != nil {
				return err
			}
		case os.IsNotExist(err):
		default:
			return err
		}
	}
	isTaken := func(p string) bool { return taken[p] }
	autoName := entry == nil || entry.AutoName
	name := noteName(memo.UID, memo.Content)
	switch {
	case rel == "":
		rel = d.vault.newPath("", name, isTaken)
		taken[rel] = true
	case autoName && !hasName(strings.TrimSuffix(path.Base(rel), path.Ext(rel)), name) && diskFingerprint != "":
		// The note still has the name Memos gave it: follow the first line.
		dir := path.Dir(rel)
		if dir == "." {
			dir = ""
		}
		renamed := d.vault.newPath(dir, name, isTaken)
		if err := d.vault.rename(rel, renamed); err != nil {
			return err
		}
		delete(taken, rel)
		taken[renamed] = true
		rel = renamed
	}

	data, fp, err := d.vault.render(n)
	if err != nil {
		return err
	}
	stat := diskStat
	if fp != diskFingerprint {
		if stat, err = d.vault.write(rel, data, n.Meta); err != nil {
			return err
		}
	}
	if entry != nil && entry.Path == rel && entry.Fingerprint == fp && entry.Stat == stat {
		return nil
	}
	return d.putIndex(ctx, &indexEntry{MemoID: memo.ID, Path: rel, Fingerprint: fp, ContentHash: contentHash(memo.Content), Stat: stat, AutoName: autoName})
}

func (d *DB) keepConflict(rel string) error {
	saved, err := d.vault.saveConflict(rel)
	if err != nil {
		return errors.Wrap(err, "failed to keep the outside edit of a note")
	}
	if saved != "" {
		slog.Warn("files driver: a note changed outside Memos at the same time as in Memos; kept the outside version",
			slog.String("path", rel), slog.String("copy", saved))
	}
	return nil
}

// pruneOrphans removes the notes of memos deleted through the driver.
func (d *DB) pruneOrphans(ctx context.Context) {
	ctx = context.WithoutCancel(ctx)
	entries, err := d.listOrphanEntries(ctx)
	if err != nil {
		slog.Error("files driver: failed to find notes of deleted memos", slog.String("error", err.Error()))
		return
	}
	for _, e := range entries {
		if _, fp, _, err := d.vault.load(e.Path); err == nil && fp != e.Fingerprint {
			if err := d.keepConflict(e.Path); err != nil {
				slog.Error("files driver: not removing note", slog.String("path", e.Path), slog.String("error", err.Error()))
				continue
			}
		}
		if err := d.vault.remove(e.Path); err != nil {
			slog.Error("files driver: failed to remove note", slog.String("path", e.Path), slog.String("error", err.Error()))
			continue
		}
		if err := d.deleteIndex(ctx, e.MemoID); err != nil {
			slog.Error("files driver: failed to forget note", slog.String("path", e.Path), slog.String("error", err.Error()))
		}
	}
	if err := d.vault.flushMeta(); err != nil {
		slog.Error("files driver: failed to write metadata file", slog.String("error", err.Error()))
	}
}

// syncLocked brings the database in line with the notes: it imports notes
// created, edited, moved, or deleted outside Memos. When full, it also writes
// every memo whose note is missing or out of date, which catches changes made
// to the database outside the driver, such as migrations. The caller holds mu.
func (d *DB) syncLocked(ctx context.Context, full bool) error {
	ctx = context.WithoutCancel(ctx)
	defer d.lastSync.Store(time.Now().UnixNano())

	files, err := d.vault.scan()
	if err != nil {
		return err
	}
	metaChanged, err := d.vault.reloadMeta()
	if err != nil {
		return err
	}
	index, err := d.loadIndex(ctx)
	if err != nil {
		return err
	}
	l := d.newLookups()

	indexed := map[string]*indexEntry{}
	var missing []*indexEntry
	for _, e := range index {
		indexed[e.Path] = e
		stat, ok := files[e.Path]
		if !ok {
			missing = append(missing, e)
			continue
		}
		if stat == e.Stat && !metaChanged {
			continue
		}
		d.importPath(ctx, e.Path, stat, e, l)
	}

	var unindexed []string
	for p := range files {
		if _, ok := indexed[p]; !ok {
			unindexed = append(unindexed, p)
		}
	}
	slices.Sort(unindexed)
	moved := map[int32]bool{}
	for _, p := range unindexed {
		if id := d.importNewPath(ctx, p, files[p], missing, moved, l); id > 0 {
			moved[id] = true
		}
	}

	var gone []*indexEntry
	for _, e := range missing {
		if !moved[e.MemoID] {
			gone = append(gone, e)
		}
	}
	if len(gone) > 0 && len(files) == 0 {
		slog.Error("files driver: every note is gone from the notes directory; not deleting any memo. Is the folder mounted?",
			slog.String("dir", d.vault.root), slog.Int("notes", len(gone)))
	} else {
		for _, e := range gone {
			d.forgetGoneNote(ctx, e)
		}
	}

	exportIDs, err := d.listUnindexedMemoIDs(ctx)
	if err != nil {
		return err
	}
	for id := range d.dirty {
		exportIDs = append(exportIDs, id)
	}
	if full {
		err = d.exportMemos(ctx, nil, false)
	} else if len(exportIDs) > 0 {
		err = d.exportMemos(ctx, exportIDs, false)
	}
	if flushErr := d.vault.flushMeta(); flushErr != nil {
		err = stderrors.Join(err, flushErr)
	}
	return err
}

// forgetGoneNote deletes the memo of a note deleted outside Memos.
func (d *DB) forgetGoneNote(ctx context.Context, e *indexEntry) {
	comments, err := d.deleteMemoRows(ctx, e.MemoID)
	if err != nil {
		slog.Error("files driver: failed to delete the memo of a deleted note", slog.String("path", e.Path), slog.String("error", err.Error()))
		return
	}
	d.vault.forget(e.Path)
	slog.Info("files driver: deleted memo whose note was deleted", slog.String("path", e.Path), slog.Int("memoID", int(e.MemoID)))
	if len(comments) > 0 {
		if err := d.exportMemos(ctx, comments, false); err != nil {
			slog.Error("files driver: failed to update comment notes", slog.String("error", err.Error()))
		}
	}
}

// loadForImport reads a note, remembering a note that cannot be read so that
// it is not retried, and logged, until it changes.
func (d *DB) loadForImport(rel string, stat fileStat) (*note, string, fileStat, bool) {
	if failed, ok := d.failed[rel]; ok && failed == stat {
		return nil, "", fileStat{}, false
	}
	n, fp, loaded, err := d.vault.load(rel)
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Warn("files driver: skipping note", slog.String("path", rel), slog.String("error", err.Error()))
			d.failed[rel] = stat
		}
		return nil, "", fileStat{}, false
	}
	delete(d.failed, rel)
	return n, fp, loaded, true
}

func (d *DB) importFailed(rel string, stat fileStat, err error) {
	slog.Warn("files driver: failed to import note", slog.String("path", rel), slog.String("error", err.Error()))
	d.failed[rel] = stat
}

// importPath imports an indexed note that changed on disk.
func (d *DB) importPath(ctx context.Context, rel string, stat fileStat, e *indexEntry, l *lookups) {
	n, fp, loaded, ok := d.loadForImport(rel, stat)
	if !ok {
		return
	}
	if fp == e.Fingerprint {
		e.Stat = loaded
		if err := d.putIndex(ctx, e); err != nil {
			slog.Error("files driver: failed to record note", slog.String("path", rel), slog.String("error", err.Error()))
		}
		return
	}
	memo, err := d.getMemo(ctx, e.MemoID)
	if err != nil {
		d.importFailed(rel, stat, err)
		return
	}
	if memo == nil {
		// The memo was deleted from the database outside the driver: the note
		// becomes a new memo.
		if err := d.deleteIndex(ctx, e.MemoID); err != nil {
			d.importFailed(rel, stat, err)
			return
		}
		d.importNewPath(ctx, rel, stat, nil, nil, l)
		return
	}
	if err := d.applyNote(ctx, memo, rel, n, fp, loaded, e.AutoName); err != nil {
		d.importFailed(rel, stat, err)
	}
}

// importNewPath imports a note the index does not know. It is a memo's note
// that was moved when its UID, or in modes without frontmatter its content,
// matches a memo whose note is missing; otherwise it becomes a new memo. It
// returns the ID of the memo the note was matched to or created for.
func (d *DB) importNewPath(ctx context.Context, rel string, stat fileStat, missing []*indexEntry, matched map[int32]bool, l *lookups) int32 {
	n, fp, loaded, ok := d.loadForImport(rel, stat)
	if !ok {
		return 0
	}

	var memo *store.Memo
	var err error
	if n.Meta != nil && n.Meta.UID != "" {
		memo, err = d.getMemoByUID(ctx, n.Meta.UID)
		if err != nil {
			d.importFailed(rel, stat, err)
			return 0
		}
		if memo != nil && !d.memoNoteMissing(ctx, memo.ID, missing, matched) {
			// A copy of another memo's note: it becomes a memo of its own.
			memo = nil
			n.Meta.UID = ""
		}
	} else if d.vault.mode != profile.FilesMetadataFrontmatter || n.Meta == nil {
		hash := contentHash(n.Content)
		for _, e := range missing {
			if !matched[e.MemoID] && e.ContentHash == hash {
				if memo, err = d.getMemo(ctx, e.MemoID); err != nil {
					d.importFailed(rel, stat, err)
					return 0
				}
				break
			}
		}
	}

	if memo != nil {
		for _, e := range missing {
			if e.MemoID == memo.ID {
				d.vault.moved(e.Path, rel)
				if n.Meta == nil && d.vault.mode == profile.FilesMetadataJSON {
					n.Meta = cloneMeta(d.vault.meta[rel])
					_, fp, _ = d.vault.render(n)
				}
				slog.Info("files driver: note moved", slog.String("from", e.Path), slog.String("to", rel))
			}
		}
		// A note moved or renamed outside Memos keeps the name it was given.
		if err := d.applyNote(ctx, memo, rel, n, fp, loaded, false); err != nil {
			d.importFailed(rel, stat, err)
			return 0
		}
		return memo.ID
	}

	id, err := d.createFromNote(ctx, rel, n, loaded, l)
	if err != nil {
		d.importFailed(rel, stat, err)
		return 0
	}
	return id
}

// memoNoteMissing reports whether the memo's indexed note is gone, or it has
// none, so a note naming its UID may take its place.
func (d *DB) memoNoteMissing(ctx context.Context, memoID int32, missing []*indexEntry, matched map[int32]bool) bool {
	if matched[memoID] {
		return false
	}
	for _, e := range missing {
		if e.MemoID == memoID {
			return true
		}
	}
	entries, err := d.loadIndexEntries(ctx, []int32{memoID})
	return err == nil && entries[memoID] == nil
}

func (d *DB) getMemo(ctx context.Context, id int32) (*store.Memo, error) {
	memos, err := d.Driver.ListMemos(ctx, &store.FindMemo{ID: &id})
	if err != nil || len(memos) == 0 {
		return nil, err
	}
	return memos[0], nil
}

func (d *DB) getMemoByUID(ctx context.Context, uid string) (*store.Memo, error) {
	memos, err := d.Driver.ListMemos(ctx, &store.FindMemo{UID: &uid})
	if err != nil || len(memos) == 0 {
		return nil, err
	}
	return memos[0], nil
}

// derivedPayload returns the memo payload for content: the existing payload
// with tags and property recomputed, and the note's location when the note
// carries metadata.
func (d *DB) derivedPayload(base *storepb.MemoPayload, content string, meta *noteMeta, contentChanged bool) (*storepb.MemoPayload, error) {
	payload := &storepb.MemoPayload{}
	if base != nil {
		payload = proto.CloneOf(base)
	}
	if contentChanged {
		data, err := d.markdown.ExtractAll([]byte(content))
		if err != nil {
			return nil, errors.Wrap(err, "failed to extract markdown metadata")
		}
		payload.Tags, payload.Property = data.Tags, data.Property
	}
	if meta != nil && d.vault.mode != profile.FilesMetadataDB {
		if meta.Location == nil {
			payload.Location = nil
		} else {
			payload.Location = &storepb.MemoPayload_Location{Placeholder: meta.Location.Placeholder, Latitude: meta.Location.Latitude, Longitude: meta.Location.Longitude}
		}
	}
	return payload, nil
}

// applyNote updates a memo from its note, then records the note and writes it
// back if the memo's metadata reads differently from what the note said.
func (d *DB) applyNote(ctx context.Context, memo *store.Memo, rel string, n *note, fp string, stat fileStat, autoName bool) error {
	update := &store.UpdateMemo{ID: memo.ID}
	changed := false
	contentChanged := n.Content != memo.Content
	if contentChanged {
		update.Content = &n.Content
		changed = true
	}
	meta := n.Meta
	if meta != nil {
		if v := store.Visibility(meta.Visibility); isValidVisibility(v) && v != memo.Visibility && (v != store.SpaceAudience || memo.SpaceID != nil) {
			update.Visibility = &v
			changed = true
		}
		if meta.Pinned != memo.Pinned {
			update.Pinned = &meta.Pinned
			changed = true
		}
		rowStatus := store.Normal
		if meta.Archived {
			rowStatus = store.Archived
		}
		if rowStatus != memo.RowStatus {
			update.RowStatus = &rowStatus
			changed = true
		}
		if !meta.Created.IsZero() && meta.Created.Unix() != memo.CreatedTs {
			ts := meta.Created.Unix()
			update.CreatedTs = &ts
			changed = true
		}
	}
	payload, err := d.derivedPayload(memo.Payload, n.Content, meta, contentChanged)
	if err != nil {
		return err
	}
	if !proto.Equal(payload, memo.Payload) {
		update.Payload = payload
		changed = true
	}
	if meta != nil && !meta.Updated.IsZero() && meta.Updated.Unix() != memo.UpdatedTs {
		ts := meta.Updated.Unix()
		update.UpdatedTs = &ts
		changed = true
	} else if changed {
		ts := time.Unix(0, stat.ModNs).Unix()
		update.UpdatedTs = &ts
	}
	if changed {
		if err := d.Driver.UpdateMemo(ctx, update); err != nil {
			return errors.Wrap(err, "failed to update memo")
		}
		slog.Info("files driver: imported note edit", slog.String("path", rel), slog.Int("memoID", int(memo.ID)))
	}
	if err := d.putIndex(ctx, &indexEntry{MemoID: memo.ID, Path: rel, Fingerprint: fp, ContentHash: contentHash(n.Content), Stat: stat, AutoName: autoName}); err != nil {
		return err
	}
	return d.exportMemos(ctx, []int32{memo.ID}, false)
}

// createFromNote creates a memo for a note the database does not know, then
// writes the note back with the memo's metadata.
func (d *DB) createFromNote(ctx context.Context, rel string, n *note, stat fileStat, l *lookups) (int32, error) {
	meta := n.Meta
	if meta == nil {
		meta = &noteMeta{}
	}

	creatorID, err := d.noteCreator(ctx, meta, l)
	if err != nil {
		return 0, err
	}
	if creatorID == nil {
		return 0, errors.New("no user to own the note yet; it is imported once an administrator exists")
	}
	uid, err := d.noteUID(ctx, rel, meta.UID)
	if err != nil {
		return 0, err
	}
	modified := time.Unix(0, stat.ModNs)
	create := &store.Memo{
		UID:        uid,
		CreatorID:  *creatorID,
		Content:    n.Content,
		Visibility: store.Private,
		CreatedTs:  modified.Unix(),
		UpdatedTs:  modified.Unix(),
	}
	if meta.Space != "" {
		if create.SpaceID, err = l.spaceID(ctx, meta.Space); err != nil {
			return 0, err
		}
	}
	if v := store.Visibility(meta.Visibility); isValidVisibility(v) && (v != store.SpaceAudience || create.SpaceID != nil) {
		create.Visibility = v
	}
	if !meta.Created.IsZero() {
		create.CreatedTs = meta.Created.Unix()
	}
	if !meta.Updated.IsZero() {
		create.UpdatedTs = meta.Updated.Unix()
	}
	if create.Payload, err = d.derivedPayload(nil, n.Content, n.Meta, true); err != nil {
		return 0, err
	}
	memo, err := d.Driver.CreateMemo(ctx, create)
	if err != nil {
		return 0, errors.Wrap(err, "failed to create memo")
	}

	if meta.Pinned || meta.Archived {
		update := &store.UpdateMemo{ID: memo.ID, Pinned: &meta.Pinned}
		if meta.Archived {
			archived := store.Archived
			update.RowStatus = &archived
		}
		if err := d.Driver.UpdateMemo(ctx, update); err != nil {
			return 0, errors.Wrap(err, "failed to update new memo")
		}
	}
	if meta.Parent != "" {
		parent, err := d.getMemoByUID(ctx, meta.Parent)
		if err != nil {
			return 0, err
		}
		if parent != nil && parent.ID != memo.ID {
			if _, err := d.Driver.UpsertMemoRelation(ctx, &store.MemoRelation{MemoID: memo.ID, RelatedMemoID: parent.ID, Type: store.MemoRelationComment}); err != nil {
				return 0, errors.Wrap(err, "failed to link comment")
			}
		}
	}
	slog.Info("files driver: imported new note", slog.String("path", rel), slog.Int("memoID", int(memo.ID)))

	_, fp, _ := d.vault.render(n)
	if err := d.putIndex(ctx, &indexEntry{MemoID: memo.ID, Path: rel, Fingerprint: fp, ContentHash: contentHash(n.Content), Stat: stat}); err != nil {
		return 0, err
	}
	return memo.ID, d.exportMemos(ctx, []int32{memo.ID}, false)
}

func (d *DB) noteCreator(ctx context.Context, meta *noteMeta, l *lookups) (*int32, error) {
	if meta.Creator != "" {
		id, err := l.userID(ctx, meta.Creator)
		if err != nil || id != nil {
			return id, err
		}
	}
	return l.defaultOwner(ctx)
}

// noteUID picks the UID of a new memo: the note's own when it is valid and
// free, else the file name's, else a generated one.
func (d *DB) noteUID(ctx context.Context, rel, uid string) (string, error) {
	stem := strings.TrimSuffix(path.Base(rel), path.Ext(rel))
	for _, candidate := range []string{uid, stem} {
		if candidate == "" || !identifier.UIDMatcher.MatchString(candidate) {
			continue
		}
		existing, err := d.getMemoByUID(ctx, candidate)
		if err != nil {
			return "", err
		}
		if existing == nil {
			return candidate, nil
		}
	}
	return shortuuid.New(), nil
}
