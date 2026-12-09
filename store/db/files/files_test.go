package files

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/usememos/memos/internal/profile"
	"github.com/usememos/memos/store"
	"github.com/usememos/memos/store/db/sqlite"
)

type fixture struct {
	ctx   context.Context
	store *store.Store
	db    *DB
	dir   string
	owner *store.User
}

func newFixture(t *testing.T, mode string) *fixture {
	t.Helper()
	p := &profile.Profile{Data: t.TempDir(), Driver: "files", FilesMetadata: mode}
	require.NoError(t, p.Validate())
	return openFixture(t, p)
}

func openFixture(t *testing.T, p *profile.Profile) *fixture {
	t.Helper()
	ctx := context.Background()
	driver, err := NewDB(p)
	require.NoError(t, err)
	st := store.New(driver, p)
	require.NoError(t, st.Migrate(ctx))
	t.Cleanup(func() { _ = st.Close() })
	f := &fixture{ctx: ctx, store: st, db: driver.(*DB), dir: p.DSN}
	admin := store.RoleAdmin
	users, err := st.ListUsers(ctx, &store.FindUser{Role: &admin})
	require.NoError(t, err)
	if len(users) > 0 {
		f.owner = users[0]
	} else {
		f.owner, err = st.CreateUser(ctx, &store.User{Username: "frida", Role: store.RoleAdmin, PasswordHash: "hash"})
		require.NoError(t, err)
	}
	return f
}

func (f *fixture) sync(t *testing.T) {
	t.Helper()
	f.db.mu.Lock()
	defer f.db.mu.Unlock()
	f.db.initialSyncLocked(f.ctx)
	require.NoError(t, f.db.syncLocked(f.ctx, false))
}

func (f *fixture) read(t *testing.T, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.dir, filepath.FromSlash(rel)))
	require.NoError(t, err)
	return string(data)
}

// write replaces a note as an outside editor would, moving its time forward so
// the change is seen even on coarse file systems.
func (f *fixture) write(t *testing.T, rel, data string) {
	t.Helper()
	target := filepath.Join(f.dir, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
	require.NoError(t, os.WriteFile(target, []byte(data), 0o644))
	later := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(target, later, later))
}

// pathOf returns the note path the index records for a memo.
func (f *fixture) pathOf(t *testing.T, memoID int32) string {
	t.Helper()
	entries, err := f.db.loadIndexEntries(f.ctx, []int32{memoID})
	require.NoError(t, err)
	require.NotNil(t, entries[memoID])
	return entries[memoID].Path
}

func (f *fixture) createMemo(t *testing.T, uid, content string) *store.Memo {
	t.Helper()
	memo, err := f.store.CreateMemo(f.ctx, &store.Memo{UID: uid, CreatorID: f.owner.ID, Content: content, Visibility: store.Private})
	require.NoError(t, err)
	return memo
}

func (f *fixture) memo(t *testing.T, uid string) *store.Memo {
	t.Helper()
	memo, err := f.store.GetMemo(f.ctx, &store.FindMemo{UID: &uid})
	require.NoError(t, err)
	return memo
}

func TestFrontmatterNotesFollowMemoChanges(t *testing.T) {
	f := newFixture(t, profile.FilesMetadataFrontmatter)
	memo := f.createMemo(t, "first", "Hello #work")

	data := f.read(t, "Hello.md")
	require.True(t, strings.HasPrefix(data, "---\nuid: first\ncreator: frida\ncreated: "), data)
	require.Contains(t, data, "visibility: PRIVATE\n")
	require.True(t, strings.HasSuffix(data, "---\nHello #work"), data)
	require.NotContains(t, data, "pinned")

	pinned, archived := true, store.Archived
	require.NoError(t, f.store.UpdateMemo(f.ctx, &store.UpdateMemo{ID: memo.ID, Pinned: &pinned, RowStatus: &archived}))
	data = f.read(t, "Hello.md")
	require.Contains(t, data, "pinned: true\n")
	require.Contains(t, data, "archived: true\n")

	require.NoError(t, f.store.DeleteMemo(f.ctx, &store.DeleteMemo{ID: memo.ID}))
	_, err := os.Stat(filepath.Join(f.dir, "Hello.md"))
	require.True(t, os.IsNotExist(err))
}

func TestCommentNoteNamesParent(t *testing.T) {
	f := newFixture(t, profile.FilesMetadataFrontmatter)
	parent := f.createMemo(t, "parent", "parent")
	_, err := f.store.CreateMemoComment(f.ctx, &store.Memo{UID: "reply", CreatorID: f.owner.ID, Content: "reply", Visibility: store.Private}, parent.ID, f.owner.ID)
	require.NoError(t, err)
	require.Contains(t, f.read(t, "reply.md"), "parent: parent\n")
}

func TestOutsideEditIsImportedAndUserKeysKept(t *testing.T) {
	f := newFixture(t, profile.FilesMetadataFrontmatter)
	created := f.createMemo(t, "note", "old")
	f.sync(t)

	data := f.read(t, "old.md")
	data = strings.Replace(data, "visibility: PRIVATE\n", "visibility: PUBLIC\npinned: true\naliases:\n  - Note\n", 1)
	data = strings.Replace(data, "---\nold", "---\nnew #idea", 1)
	f.write(t, "old.md", data)
	f.sync(t)

	memo := f.memo(t, "note")
	require.Equal(t, "new.md", f.pathOf(t, created.ID), "a note Memos named follows its first line")
	require.Equal(t, "new #idea", memo.Content)
	require.Equal(t, store.Public, memo.Visibility)
	require.True(t, memo.Pinned)
	require.Equal(t, []string{"idea"}, memo.Payload.Tags)

	// A change made in Memos keeps the key Memos does not own.
	content := "newer"
	require.NoError(t, f.store.UpdateMemo(f.ctx, &store.UpdateMemo{ID: memo.ID, Content: &content}))
	data = f.read(t, "newer.md")
	require.Contains(t, data, "aliases:\n  - Note\n")
	require.True(t, strings.HasSuffix(data, "---\nnewer"), data)
}

func TestNewNoteBecomesMemo(t *testing.T) {
	f := newFixture(t, profile.FilesMetadataFrontmatter)
	f.sync(t)
	f.write(t, "Shopping list.md", "milk\n#errand")
	f.write(t, "projects/todo.md", "---\ntags: [a]\nvisibility: protected\ncreated: 2024-03-01\n---\nship it")
	f.sync(t)

	todo := f.memo(t, "todo")
	require.NotNil(t, todo, "file name becomes the UID when it is a valid one")
	require.Equal(t, store.Protected, todo.Visibility)
	require.Equal(t, "ship it", todo.Content)
	require.Equal(t, time.Date(2024, 3, 1, 0, 0, 0, 0, time.Local).Unix(), todo.CreatedTs)
	data := f.read(t, "projects/todo.md")
	require.Contains(t, data, "uid: todo\n")
	require.Contains(t, data, "tags: [a]\n")

	memos, err := f.store.ListMemos(f.ctx, &store.FindMemo{})
	require.NoError(t, err)
	require.Len(t, memos, 2)
	var shopping *store.Memo
	for _, m := range memos {
		if m.UID != "todo" {
			shopping = m
		}
	}
	require.Equal(t, f.owner.ID, shopping.CreatorID)
	require.Equal(t, []string{"errand"}, shopping.Payload.Tags)
	require.Contains(t, f.read(t, "Shopping list.md"), "uid: "+shopping.UID+"\n")
}

func TestMovedNoteKeepsItsMemo(t *testing.T) {
	for _, mode := range []string{profile.FilesMetadataFrontmatter, profile.FilesMetadataJSON, profile.FilesMetadataDB} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t, mode)
			memo := f.createMemo(t, "moving", "moving content")
			f.createMemo(t, "staying", "staying")
			f.sync(t)
			require.NoError(t, os.MkdirAll(filepath.Join(f.dir, "archive"), 0o755))
			require.NoError(t, os.Rename(filepath.Join(f.dir, "moving content.md"), filepath.Join(f.dir, "archive", "Moved.md")))
			f.sync(t)

			moved := f.memo(t, "moving")
			require.NotNil(t, moved)
			require.Equal(t, memo.ID, moved.ID)
			entries, err := f.db.loadIndexEntries(f.ctx, []int32{memo.ID})
			require.NoError(t, err)
			require.Equal(t, "archive/Moved.md", entries[memo.ID].Path)
		})
	}
}

func TestDeletedNoteDeletesMemo(t *testing.T) {
	f := newFixture(t, profile.FilesMetadataFrontmatter)
	f.createMemo(t, "gone", "gone")
	f.createMemo(t, "kept", "kept")
	f.sync(t)
	require.NoError(t, os.Remove(filepath.Join(f.dir, "gone.md")))
	f.sync(t)
	require.Nil(t, f.memo(t, "gone"))
	require.NotNil(t, f.memo(t, "kept"))

	// An emptied folder looks like an unmounted one: nothing is deleted.
	require.NoError(t, os.Remove(filepath.Join(f.dir, "kept.md")))
	f.sync(t)
	require.NotNil(t, f.memo(t, "kept"))
}

func TestCopiedNoteGetsItsOwnUID(t *testing.T) {
	f := newFixture(t, profile.FilesMetadataFrontmatter)
	f.createMemo(t, "original", "same")
	f.sync(t)
	f.write(t, "copy.md", f.read(t, "same.md"))
	f.sync(t)

	memos, err := f.store.ListMemos(f.ctx, &store.FindMemo{})
	require.NoError(t, err)
	require.Len(t, memos, 2)
	require.Contains(t, f.read(t, "copy.md"), "uid: copy\n")
}

func TestOutsideEditRacingMemosEditIsKept(t *testing.T) {
	f := newFixture(t, profile.FilesMetadataFrontmatter)
	memo := f.createMemo(t, "race", "base")
	f.sync(t)
	f.write(t, "base.md", strings.Replace(f.read(t, "base.md"), "---\nbase", "---\noutside", 1))

	content := "inside"
	require.NoError(t, f.store.UpdateMemo(f.ctx, &store.UpdateMemo{ID: memo.ID, Content: &content}))
	require.True(t, strings.HasSuffix(f.read(t, "inside.md"), "---\ninside"))
	conflicts, err := filepath.Glob(filepath.Join(f.dir, stateDir, "conflicts", "base.*.md"))
	require.NoError(t, err)
	require.Len(t, conflicts, 1)
	saved, err := os.ReadFile(conflicts[0])
	require.NoError(t, err)
	require.Contains(t, string(saved), "outside")
}

func TestUnreadableFrontmatterIsLeftAlone(t *testing.T) {
	f := newFixture(t, profile.FilesMetadataFrontmatter)
	f.createMemo(t, "broken", "fine")
	f.sync(t)
	broken := "---\nuid: [unclosed\n---\nchanged"
	f.write(t, "fine.md", broken)
	f.sync(t)
	require.Equal(t, "fine", f.memo(t, "broken").Content)
	require.Equal(t, broken, f.read(t, "fine.md"))
}

func TestJSONMetadataMode(t *testing.T) {
	f := newFixture(t, profile.FilesMetadataJSON)
	f.createMemo(t, "plain", "just content")
	require.Equal(t, "just content", f.read(t, "just content.md"))

	metaFile := metadataFile{}
	require.NoError(t, json.Unmarshal([]byte(f.read(t, ".memos/metadata.json")), &metaFile))
	require.Equal(t, "plain", metaFile.Notes["just content.md"].UID)
	require.Equal(t, "PRIVATE", metaFile.Notes["just content.md"].Visibility)

	f.sync(t)
	metaFile.Notes["just content.md"].Pinned = true
	data, err := json.Marshal(metaFile)
	require.NoError(t, err)
	f.write(t, ".memos/metadata.json", string(data))
	f.sync(t)
	require.True(t, f.memo(t, "plain").Pinned)
}

func TestDBMetadataMode(t *testing.T) {
	f := newFixture(t, profile.FilesMetadataDB)
	memo := f.createMemo(t, "plain", "just content")
	pinned := true
	require.NoError(t, f.store.UpdateMemo(f.ctx, &store.UpdateMemo{ID: memo.ID, Pinned: &pinned}))
	require.Equal(t, "just content", f.read(t, "just content.md"))
	_, err := os.Stat(filepath.Join(f.dir, stateDir))
	require.True(t, os.IsNotExist(err))

	f.sync(t)
	f.write(t, "just content.md", "edited")
	f.sync(t)
	edited := f.memo(t, "plain")
	require.Equal(t, "edited", edited.Content)
	require.True(t, edited.Pinned)
}

// TestExistingDatabaseIsExported covers moving an instance to the files
// driver: its SQLite database becomes the index and every memo gets a note.
func TestExistingDatabaseIsExported(t *testing.T) {
	p := &profile.Profile{Data: t.TempDir(), Driver: "files"}
	require.NoError(t, p.Validate())
	ctx := context.Background()

	sqliteProfile := *p
	sqliteProfile.Driver, sqliteProfile.DSN = "sqlite", p.FilesIndexDSN()
	sqliteDriver, err := sqlite.NewDB(&sqliteProfile)
	require.NoError(t, err)
	old := store.New(sqliteDriver, &sqliteProfile)
	require.NoError(t, old.Migrate(ctx))
	user, err := old.CreateUser(ctx, &store.User{Username: "frida", Role: store.RoleAdmin, PasswordHash: "hash"})
	require.NoError(t, err)
	_, err = old.CreateMemo(ctx, &store.Memo{UID: "legacy", CreatorID: user.ID, Content: "from sqlite", Visibility: store.Public})
	require.NoError(t, err)
	require.NoError(t, old.Close())

	f := openFixture(t, p)
	f.sync(t)
	data := f.read(t, "from sqlite.md")
	require.Contains(t, data, "visibility: PUBLIC\n")
	require.True(t, strings.HasSuffix(data, "---\nfrom sqlite"))
}

func TestFrontmatterRoundTrip(t *testing.T) {
	created := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	n := &note{
		Meta: &noteMeta{
			UID: "123", Creator: "frida", Created: created, Updated: created, Visibility: "SPACE",
			Space: "team", Parent: "p", Pinned: true, Location: &noteLocation{Placeholder: "Oslo", Latitude: 59.91, Longitude: 10.75},
		},
		Content: "---\nnot frontmatter\n---\nbody",
	}
	data, err := renderFrontmatterNote(n)
	require.NoError(t, err)
	require.Contains(t, string(data), "uid: \"123\"\n")
	require.Contains(t, string(data), "created: 2026-12-09T10:00:00Z\n")

	parsed, err := parseFrontmatterNote(data)
	require.NoError(t, err)
	require.Equal(t, n.Content, parsed.Content)
	require.Equal(t, n.Meta.UID, parsed.Meta.UID)
	require.True(t, n.Meta.Created.Equal(parsed.Meta.Created))
	require.Equal(t, n.Meta.Location, parsed.Meta.Location)
	require.True(t, parsed.Meta.Pinned)

	again, err := renderFrontmatterNote(parsed)
	require.NoError(t, err)
	require.Equal(t, string(data), string(again))
}

func TestNotesAreNamedByFirstLine(t *testing.T) {
	f := newFixture(t, profile.FilesMetadataFrontmatter)
	first := f.createMemo(t, "a", "# Weekly plan #work\n\nbody")
	second := f.createMemo(t, "b", "Weekly plan")
	empty := f.createMemo(t, "c", "#onlytag")
	require.Equal(t, "Weekly plan.md", f.pathOf(t, first.ID))
	require.Equal(t, "Weekly plan 2.md", f.pathOf(t, second.ID))
	require.Equal(t, "c.md", f.pathOf(t, empty.ID), "no title falls back to the UID")

	// Editing the first line in Memos renames the note.
	content := "Monthly plan\n\nbody"
	require.NoError(t, f.store.UpdateMemo(f.ctx, &store.UpdateMemo{ID: first.ID, Content: &content}))
	require.Equal(t, "Monthly plan.md", f.pathOf(t, first.ID))
	_, err := os.Stat(filepath.Join(f.dir, "Weekly plan.md"))
	require.True(t, os.IsNotExist(err))
	// A numbered duplicate keeps its number while the title is unchanged.
	f.sync(t)
	require.Equal(t, "Weekly plan 2.md", f.pathOf(t, second.ID))

	// A note renamed by the user keeps its name.
	require.NoError(t, os.MkdirAll(filepath.Join(f.dir, "work"), 0o755))
	require.NoError(t, os.Rename(filepath.Join(f.dir, "Monthly plan.md"), filepath.Join(f.dir, "work", "Plans.md")))
	f.sync(t)
	content = "Yearly plan"
	require.NoError(t, f.store.UpdateMemo(f.ctx, &store.UpdateMemo{ID: first.ID, Content: &content}))
	require.Equal(t, "work/Plans.md", f.pathOf(t, first.ID))
}

func TestTitleOf(t *testing.T) {
	for content, want := range map[string]string{
		"\n\n## Shopping list\nmilk":        "Shopping list",
		"- [ ] Call **Ana** about #work":    "Call Ana about",
		"> See [the docs](https://x.y) now": "See the docs now",
		"a/b: c? <d> | e # f ^g [h]":        "a b c d e f g h",
		"...hidden":                         "hidden",
		"CON":                               "",
		"#tag only":                         "only",
		"":                                  "",
		strings.Repeat("word ", 30):         strings.TrimSpace(strings.Repeat("word ", 12)),
	} {
		require.Equal(t, want, titleOf(content), content)
	}
	require.True(t, hasName("Plan 2", "Plan"))
	require.False(t, hasName("Plan B", "Plan"))
}
