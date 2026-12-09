package files

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/pkg/errors"

	"github.com/usememos/memos/internal/profile"
)

// stateDir is the vault folder the driver keeps its own files in. Like every
// dot folder it is skipped when scanning for notes, by Obsidian too.
const stateDir = ".memos"

// fileStat is what tells a file changed since the driver last looked at it.
type fileStat struct {
	ModNs int64
	Size  int64
}

func statOf(info fs.FileInfo) fileStat {
	return fileStat{ModNs: info.ModTime().UnixNano(), Size: info.Size()}
}

// vault reads and writes the note files under root. Paths are relative to
// root, slash-separated, and name a regular .md file.
type vault struct {
	root string
	mode string

	// The JSON metadata file, in json mode: entries keyed by note path.
	metaPath  string
	meta      map[string]*noteMeta
	metaStat  fileStat
	metaDirty bool
}

type metadataFile struct {
	Version int                  `json:"version"`
	Notes   map[string]*noteMeta `json:"notes"`
}

func newVault(root, mode string) *vault {
	return &vault{
		root:     root,
		mode:     mode,
		metaPath: filepath.Join(root, stateDir, "metadata.json"),
		meta:     map[string]*noteMeta{},
	}
}

func (v *vault) abs(rel string) string {
	return filepath.Join(v.root, filepath.FromSlash(rel))
}

// scan lists every note: regular .md files, skipping dot files and folders.
func (v *vault) scan() (map[string]fileStat, error) {
	if info, err := os.Stat(v.root); err != nil {
		return nil, errors.Wrap(err, "notes directory is not available")
	} else if !info.IsDir() {
		return nil, errors.Errorf("notes directory %s is not a directory", v.root)
	}
	found := map[string]fileStat{}
	err := filepath.WalkDir(v.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == v.root {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || !strings.EqualFold(filepath.Ext(d.Name()), ".md") {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		rel, err := filepath.Rel(v.root, p)
		if err != nil {
			return err
		}
		found[filepath.ToSlash(rel)] = statOf(info)
		return nil
	})
	if err != nil {
		return nil, errors.Wrap(err, "failed to scan notes directory")
	}
	return found, nil
}

// load reads a note and returns it with its fingerprint: a hash of everything
// the note says, so a changed fingerprint means the note changed.
func (v *vault) load(rel string) (*note, string, fileStat, error) {
	f, err := os.Open(v.abs(rel))
	if err != nil {
		return nil, "", fileStat{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, "", fileStat{}, err
	}
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(f); err != nil {
		return nil, "", fileStat{}, err
	}
	data := buf.Bytes()

	var n *note
	switch v.mode {
	case profile.FilesMetadataFrontmatter:
		n, err = parseFrontmatterNote(data)
		if err != nil {
			return nil, "", fileStat{}, err
		}
	case profile.FilesMetadataJSON:
		n = &note{Content: string(data), Meta: cloneMeta(v.meta[rel])}
	default:
		n = &note{Content: string(data)}
	}
	return n, v.fingerprint(data, n.Meta), statOf(info), nil
}

// render returns the bytes of the note file and the fingerprint the note
// would have once written.
func (v *vault) render(n *note) ([]byte, string, error) {
	var data []byte
	if v.mode == profile.FilesMetadataFrontmatter {
		var err error
		if data, err = renderFrontmatterNote(n); err != nil {
			return nil, "", err
		}
	} else {
		data = []byte(n.Content)
	}
	return data, v.fingerprint(data, n.Meta), nil
}

func (v *vault) fingerprint(data []byte, meta *noteMeta) string {
	h := sha256.New()
	h.Write(data)
	if v.mode == profile.FilesMetadataJSON {
		h.Write([]byte{0})
		if meta != nil {
			encoded, _ := json.Marshal(meta)
			h.Write(encoded)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func contentHash(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

// write replaces the note file atomically and records its metadata in json mode.
func (v *vault) write(rel string, data []byte, meta *noteMeta) (fileStat, error) {
	stat, err := writeFileAtomic(v.abs(rel), data)
	if err != nil {
		return fileStat{}, err
	}
	if v.mode == profile.FilesMetadataJSON {
		v.setMeta(rel, meta)
	}
	return stat, nil
}

func (v *vault) remove(rel string) error {
	if err := os.Remove(v.abs(rel)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return errors.Wrapf(err, "failed to remove note %s", rel)
	}
	v.forget(rel)
	return nil
}

// forget drops what the vault keeps about a note path that is gone.
func (v *vault) forget(rel string) {
	if _, ok := v.meta[rel]; ok {
		delete(v.meta, rel)
		v.metaDirty = true
	}
}

// moved carries a note's JSON metadata over to the path it was moved to.
func (v *vault) moved(from, to string) {
	if meta, ok := v.meta[from]; ok {
		delete(v.meta, from)
		v.meta[to] = meta
		v.metaDirty = true
	}
}

func (v *vault) setMeta(rel string, meta *noteMeta) {
	if meta == nil {
		v.forget(rel)
		return
	}
	v.meta[rel] = cloneMeta(meta)
	v.metaDirty = true
}

// newPath picks a free path in folder dir ("" for the top) for a note named
// name, numbering it when the name is taken.
func (v *vault) newPath(dir, name string, taken func(string) bool) string {
	for i := 1; ; i++ {
		file := name + ".md"
		if i > 1 {
			file = name + " " + strconv.Itoa(i) + ".md"
		}
		rel := path.Join(dir, file)
		if taken(rel) {
			continue
		}
		if _, err := os.Lstat(v.abs(rel)); errors.Is(err, fs.ErrNotExist) {
			return rel
		}
	}
}

// rename moves a note, and its JSON metadata, to a free path.
func (v *vault) rename(from, to string) error {
	if err := os.Rename(v.abs(from), v.abs(to)); err != nil {
		return errors.Wrapf(err, "failed to rename note %s", from)
	}
	v.moved(from, to)
	return nil
}

// saveConflict keeps a note's unimported outside edit before the driver
// overwrites it, under .memos/conflicts.
func (v *vault) saveConflict(rel string) (string, error) {
	data, err := os.ReadFile(v.abs(rel))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	ext := path.Ext(rel)
	name := strings.TrimSuffix(rel, ext) + "." + time.Now().UTC().Format("20060102T150405Z") + ext
	target := filepath.Join(v.root, stateDir, "conflicts", filepath.FromSlash(name))
	if _, err := writeFileAtomic(target, data); err != nil {
		return "", err
	}
	return target, nil
}

// reloadMeta reads the JSON metadata file when it changed since the driver
// last wrote or read it, and reports whether it did.
func (v *vault) reloadMeta() (bool, error) {
	if v.mode != profile.FilesMetadataJSON {
		return false, nil
	}
	info, err := os.Stat(v.metaPath)
	if errors.Is(err, fs.ErrNotExist) {
		changed := len(v.meta) > 0 || v.metaStat != (fileStat{})
		v.meta, v.metaStat = map[string]*noteMeta{}, fileStat{}
		return changed, nil
	} else if err != nil {
		return false, errors.Wrap(err, "failed to stat metadata file")
	}
	if statOf(info) == v.metaStat {
		return false, nil
	}
	data, err := os.ReadFile(v.metaPath)
	if err != nil {
		return false, errors.Wrap(err, "failed to read metadata file")
	}
	file := metadataFile{}
	if err := json.Unmarshal(data, &file); err != nil {
		return false, errors.Wrapf(err, "failed to parse metadata file %s", v.metaPath)
	}
	if file.Notes == nil {
		file.Notes = map[string]*noteMeta{}
	}
	v.meta, v.metaStat, v.metaDirty = file.Notes, statOf(info), false
	return true, nil
}

// flushMeta writes the JSON metadata file when it has unwritten changes.
func (v *vault) flushMeta() error {
	if v.mode != profile.FilesMetadataJSON || !v.metaDirty {
		return nil
	}
	notes := make(map[string]*noteMeta, len(v.meta))
	maps.Copy(notes, v.meta)
	data, err := json.MarshalIndent(metadataFile{Version: 1, Notes: notes}, "", "  ")
	if err != nil {
		return errors.Wrap(err, "failed to encode metadata file")
	}
	stat, err := writeFileAtomic(v.metaPath, append(data, '\n'))
	if err != nil {
		return err
	}
	v.metaStat, v.metaDirty = stat, false
	return nil
}

func cloneMeta(meta *noteMeta) *noteMeta {
	if meta == nil {
		return nil
	}
	clone := *meta
	if meta.Location != nil {
		location := *meta.Location
		clone.Location = &location
	}
	return &clone
}

// writeFileAtomic writes data to a temporary dot file beside target and renames
// it into place, so readers and sync tools never see a partial note.
func writeFileAtomic(target string, data []byte) (fileStat, error) {
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fileStat{}, errors.Wrapf(err, "failed to create folder %s", dir)
	}
	tmp, err := os.CreateTemp(dir, ".memos-*.tmp")
	if err != nil {
		return fileStat{}, errors.Wrap(err, "failed to create temporary file")
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fileStat{}, errors.Wrapf(err, "failed to write %s", target)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fileStat{}, errors.Wrapf(err, "failed to sync %s", target)
	}
	if err := tmp.Close(); err != nil {
		return fileStat{}, errors.Wrapf(err, "failed to write %s", target)
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		return fileStat{}, errors.Wrapf(err, "failed to set mode of %s", target)
	}
	if err := os.Rename(tmpName, target); err != nil {
		return fileStat{}, errors.Wrapf(err, "failed to replace %s", target)
	}
	info, err := os.Stat(target)
	if err != nil {
		return fileStat{}, errors.Wrapf(err, "failed to stat %s", target)
	}
	return statOf(info), nil
}
