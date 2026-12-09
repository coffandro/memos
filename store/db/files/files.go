package files

import (
	"context"
	"database/sql"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/errors"

	"github.com/usememos/memos/internal/profile"
	"github.com/usememos/memos/markdown"
	"github.com/usememos/memos/store"
	"github.com/usememos/memos/store/db/sqlite"
)

// syncInterval is the least time between two scans of the notes directory for
// outside edits. Scans run when memos are read.
const syncInterval = 3 * time.Second

// DB is the files driver. It embeds the SQLite driver that holds everything
// but the notes, and overrides the memo methods to keep notes and database in
// step.
type DB struct {
	store.Driver

	db       *sql.DB
	vault    *vault
	markdown markdown.Service

	// mu serializes every change to the notes and to memos.
	mu sync.Mutex
	// ready is set once the first full sync ran on a migrated database.
	ready    atomic.Bool
	lastSync atomic.Int64
	// failed remembers notes that could not be imported, by the stat they had,
	// so they are retried only once they change. Guarded by mu.
	failed map[string]fileStat
	// dirty holds memos whose note could not be written. Guarded by mu.
	dirty map[int32]struct{}
}

// NewDB opens the index database beside the notes directory instanceProfile.DSN.
func NewDB(instanceProfile *profile.Profile) (store.Driver, error) {
	if instanceProfile == nil {
		return nil, errors.New("profile is nil")
	}
	if instanceProfile.DSN == "" {
		return nil, errors.New("notes directory required")
	}
	if instanceProfile.Data == "" {
		return nil, errors.New("data directory required")
	}
	indexProfile := *instanceProfile
	indexProfile.Driver = "sqlite"
	indexProfile.DSN = instanceProfile.FilesIndexDSN()
	inner, err := sqlite.NewDB(&indexProfile)
	if err != nil {
		return nil, errors.Wrap(err, "failed to open files index database")
	}
	mode := instanceProfile.FilesMetadata
	if mode == "" {
		mode = profile.FilesMetadataFrontmatter
	}
	return &DB{
		Driver: inner,
		db:     inner.GetDB(),
		vault:  newVault(instanceProfile.DSN, mode),
		markdown: markdown.NewService(
			markdown.WithTagExtension(),
			markdown.WithMentionExtension(),
		),
		failed: map[string]fileStat{},
		dirty:  map[int32]struct{}{},
	}, nil
}

// initialSyncLocked runs the first full sync once the database is migrated.
// The caller holds mu.
func (d *DB) initialSyncLocked(ctx context.Context) {
	if d.ready.Load() {
		return
	}
	initialized, err := d.Driver.IsInitialized(ctx)
	if err != nil || !initialized {
		return
	}
	if err := d.ensureIndexTable(ctx); err != nil {
		slog.Error("files driver: failed to prepare index", slog.String("error", err.Error()))
		return
	}
	start := time.Now()
	if err := d.syncLocked(ctx, true); err != nil {
		slog.Error("files driver: failed to sync notes", slog.String("dir", d.vault.root), slog.String("error", err.Error()))
		return
	}
	slog.Info("files driver: synced notes", slog.String("dir", d.vault.root), slog.Duration("took", time.Since(start)))
	d.ready.Store(true)
}

// maybeSync picks up outside edits before a read, at most once per
// syncInterval. A read never waits for a sync another request is running,
// except for the first one.
func (d *DB) maybeSync(ctx context.Context) {
	if !d.ready.Load() {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.initialSyncLocked(ctx)
		return
	}
	if time.Since(time.Unix(0, d.lastSync.Load())) < syncInterval || !d.mu.TryLock() {
		return
	}
	defer d.mu.Unlock()
	if err := d.syncLocked(ctx, false); err != nil {
		slog.Error("files driver: failed to sync notes", slog.String("dir", d.vault.root), slog.String("error", err.Error()))
	}
}

// lockForWrite takes mu for a memo change, after the first sync so that an
// outside edit is never overwritten unseen.
func (d *DB) lockForWrite(ctx context.Context) func() {
	d.mu.Lock()
	d.initialSyncLocked(ctx)
	return d.mu.Unlock
}

func (d *DB) ListMemos(ctx context.Context, find *store.FindMemo) ([]*store.Memo, error) {
	d.maybeSync(ctx)
	return d.Driver.ListMemos(ctx, find)
}

func (d *DB) ListMemoIDs(ctx context.Context, find *store.FindMemo) ([]int32, error) {
	d.maybeSync(ctx)
	return d.Driver.ListMemoIDs(ctx, find)
}

func (d *DB) CountUserMemos(ctx context.Context, creatorID int32) (int64, error) {
	d.maybeSync(ctx)
	return d.Driver.CountUserMemos(ctx, creatorID)
}

func (d *DB) CreateMemo(ctx context.Context, create *store.Memo) (*store.Memo, error) {
	defer d.lockForWrite(ctx)()
	memo, err := d.Driver.CreateMemo(ctx, create)
	if err != nil {
		return nil, err
	}
	d.exportIDs(ctx, memo.ID)
	return memo, nil
}

func (d *DB) UpdateMemo(ctx context.Context, update *store.UpdateMemo) error {
	defer d.lockForWrite(ctx)()
	if err := d.Driver.UpdateMemo(ctx, update); err != nil {
		return err
	}
	d.exportIDs(ctx, update.ID)
	return nil
}

func (d *DB) ApplyMemoMutation(ctx context.Context, mutation *store.MemoMutation) error {
	defer d.lockForWrite(ctx)()
	if err := d.Driver.ApplyMemoMutation(ctx, mutation); err != nil {
		return err
	}
	ids := []int32{mutation.MemoID}
	if mutation.MemoUpdate != nil {
		ids = append(ids, mutation.MemoUpdate.ID)
	}
	d.exportIDs(ctx, ids...)
	return nil
}

func (d *DB) DeleteMemo(ctx context.Context, delete *store.DeleteMemo) error {
	defer d.lockForWrite(ctx)()
	if err := d.Driver.DeleteMemo(ctx, delete); err != nil {
		return err
	}
	d.pruneOrphans(ctx)
	return nil
}

func (d *DB) DeleteMemoWithPolicy(ctx context.Context, delete *store.DeleteMemoWithPolicy) (*store.DeleteMemoWithPolicyResult, error) {
	defer d.lockForWrite(ctx)()
	result, err := d.Driver.DeleteMemoWithPolicy(ctx, delete)
	if err != nil {
		return nil, err
	}
	d.pruneOrphans(ctx)
	return result, nil
}

func (d *DB) DeleteSpace(ctx context.Context, delete *store.DeleteSpace) (*store.DeleteSpaceResult, error) {
	defer d.lockForWrite(ctx)()
	result, err := d.Driver.DeleteSpace(ctx, delete)
	if err != nil {
		return nil, err
	}
	d.pruneOrphans(ctx)
	return result, nil
}

func (d *DB) DeleteUser(ctx context.Context, delete *store.DeleteUser) (*store.DeleteUserResult, error) {
	defer d.lockForWrite(ctx)()
	result, err := d.Driver.DeleteUser(ctx, delete)
	if err != nil {
		return nil, err
	}
	d.pruneOrphans(ctx)
	return result, nil
}

// UpdateUser rewrites the user's notes when the username, which notes name as
// creator, changes.
func (d *DB) UpdateUser(ctx context.Context, update *store.UpdateUser) (*store.User, error) {
	if update.Username == nil {
		return d.Driver.UpdateUser(ctx, update)
	}
	defer d.lockForWrite(ctx)()
	user, err := d.Driver.UpdateUser(ctx, update)
	if err != nil {
		return nil, err
	}
	if d.ready.Load() {
		ids, err := d.Driver.ListMemoIDs(ctx, &store.FindMemo{CreatorID: &user.ID})
		if err != nil {
			slog.Error("files driver: failed to list notes to rename creator", slog.String("error", err.Error()))
		} else {
			d.exportIDs(ctx, ids...)
		}
	}
	return user, nil
}

// UpsertMemoRelation rewrites a comment's note, which names its parent.
func (d *DB) UpsertMemoRelation(ctx context.Context, create *store.MemoRelation) (*store.MemoRelation, error) {
	if create.Type != store.MemoRelationComment {
		return d.Driver.UpsertMemoRelation(ctx, create)
	}
	defer d.lockForWrite(ctx)()
	relation, err := d.Driver.UpsertMemoRelation(ctx, create)
	if err != nil {
		return nil, err
	}
	d.exportIDs(ctx, create.MemoID)
	return relation, nil
}

// DeleteMemoRelation rewrites the note of a memo that stops being a comment.
func (d *DB) DeleteMemoRelation(ctx context.Context, delete *store.DeleteMemoRelation) error {
	if delete.MemoID == nil || (delete.Type != nil && *delete.Type != store.MemoRelationComment) {
		return d.Driver.DeleteMemoRelation(ctx, delete)
	}
	defer d.lockForWrite(ctx)()
	if err := d.Driver.DeleteMemoRelation(ctx, delete); err != nil {
		return err
	}
	d.exportIDs(ctx, *delete.MemoID)
	return nil
}

func (d *DB) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.vault.flushMeta(); err != nil {
		slog.Error("files driver: failed to write metadata file", slog.String("error", err.Error()))
	}
	return d.Driver.Close()
}
