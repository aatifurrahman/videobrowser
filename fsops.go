package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

var (
	videoExts = toSet("mp4 m4v mov mkv avi webm 3gp 3g2 mts m2ts mpg mpeg wmv flv ogv")
	photoExts = toSet("jpg jpeg png gif webp avif bmp heic heif tif tiff dng cr2 cr3 nef arw raf orf rw2")
	showExts  = toSet("jpg jpeg png gif webp avif bmp")
	skipDirRe = regexp.MustCompile(`(?i)^(\.|@eaDir$|\$RECYCLE\.BIN$|System Volume Information$|lost\+found$)`)
)

func toSet(s string) map[string]struct{} {
	m := make(map[string]struct{})
	for _, f := range strings.Fields(s) {
		m[f] = struct{}{}
	}
	return m
}

type Config struct {
	Listen        string
	Root          string
	DataDir       string
	KeepName      string
	RemovableName string
	CopyKeep      bool
	PreserveDirs  bool
	FullHash      bool
	PIN           string
	RequireMount  bool
}

type FSManager struct {
	store *Store
	cfg   Config

	scanMu   sync.Mutex
	scanning bool
	found    int
	lastErr  string

	busyMu sync.Mutex
	busy   map[string]bool
}

func NewFSManager(store *Store, cfg Config) *FSManager {
	if cfg.KeepName == "" {
		cfg.KeepName = defaultKeep
	}
	if cfg.RemovableName == "" {
		cfg.RemovableName = defaultRm
	}
	return &FSManager{
		store: store,
		cfg:   cfg,
		busy:  make(map[string]bool),
	}
}

func (f *FSManager) KeepDir() string {
	return filepath.Join(f.store.root, f.cfg.KeepName)
}

func (f *FSManager) RemovableDir() string {
	return filepath.Join(f.store.root, f.cfg.RemovableName)
}

func (f *FSManager) DestDir(to string) string {
	if to == "kept" {
		return f.KeepDir()
	}
	return f.RemovableDir()
}

// CurrentPath returns where an item currently resides on disk.
func (f *FSManager) CurrentPath(it *Item) string {
	if it.How == "move" && it.Dest != "" && it.MovedName != "" {
		return filepath.Join(f.DestDir(it.Dest), it.MovedName)
	}
	return filepath.Join(f.store.root, filepath.FromSlash(it.Rel))
}

func (f *FSManager) OrigPath(it *Item) string {
	return filepath.Join(f.store.root, filepath.FromSlash(it.Rel))
}

func (f *FSManager) MovedPath(it *Item) string {
	if it.Dest == "" || it.MovedName == "" {
		return ""
	}
	return filepath.Join(f.DestDir(it.Dest), it.MovedName)
}

func (f *FSManager) ScanState() (bool, int, string) {
	f.scanMu.Lock()
	defer f.scanMu.Unlock()
	return f.scanning, f.found, f.lastErr
}

// inside reports whether child is equal to or strictly inside parent.
func inside(child, parent string) bool {
	rel, err := filepath.Rel(filepath.Clean(parent), filepath.Clean(child))
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}

// RecoverInterrupted finishes any cross-device move interrupted between flushing
// the new copy and removing the original source file.
func (f *FSManager) RecoverInterrupted() {
	if !f.store.IsMounted() {
		return
	}
	f.store.mu.RLock()
	var cands []*Item
	for _, it := range f.store.db.Items {
		if it.How == "move" && it.Dest != "" && it.MovedName != "" {
			cands = append(cands, it)
		}
	}
	f.store.mu.RUnlock()

	for _, it := range cands {
		orig := f.OrigPath(it)
		moved := f.MovedPath(it)
		ost, oerr := os.Stat(orig)
		mst, merr := os.Stat(moved)
		if oerr == nil && merr == nil && ost.Size() == mst.Size() {
			_ = os.Remove(orig)
		}
	}
}

func (f *FSManager) Scan(probeMeta bool) error {
	f.scanMu.Lock()
	if f.scanning {
		f.scanMu.Unlock()
		return nil
	}
	f.scanning = true
	f.found = 0
	f.lastErr = ""
	f.scanMu.Unlock()

	defer func() {
		f.scanMu.Lock()
		f.scanning = false
		f.scanMu.Unlock()
	}()

	if !f.store.IsMounted() {
		err := fmt.Errorf("storage root %s is not mounted", f.store.root)
		f.scanMu.Lock()
		f.lastErr = err.Error()
		f.scanMu.Unlock()
		return err
	}

	skipDirs := map[string]struct{}{
		filepath.Clean(f.KeepDir()):      {},
		filepath.Clean(f.RemovableDir()): {},
		filepath.Clean(f.store.dataDir):  {},
	}

	foundIDs := make(map[string]struct{})
	err := filepath.WalkDir(f.store.root, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			if errors.Is(werr, os.ErrPermission) {
				if d != nil && d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			return nil
		}
		if d.IsDir() {
			if p == f.store.root {
				return nil
			}
			clean := filepath.Clean(p)
			if _, skip := skipDirs[clean]; skip || skipDirRe.MatchString(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || strings.HasPrefix(d.Name(), "._") {
			return nil
		}
		ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(d.Name()), "."))
		_, isVid := videoExts[ext]
		_, isPho := photoExts[ext]
		if !isVid && !isPho {
			return nil
		}
		relFS, err := filepath.Rel(f.store.root, p)
		if err != nil {
			return nil
		}
		rel := filepath.ToSlash(relFS)
		id := itemIDFromRel(rel)
		foundIDs[id] = struct{}{}

		f.scanMu.Lock()
		f.found++
		f.scanMu.Unlock()

		f.store.mu.RLock()
		existing := f.store.db.Items[id]
		needMeta := existing == nil
		if existing != nil && existing.How != "move" {
			// Re-stat to refresh if file changed on disk.
			if info, ierr := d.Info(); ierr == nil {
				if existing.Size != info.Size() || existing.Mtime != info.ModTime().UnixMilli() || existing.Dur == 0 {
					needMeta = true
				}
			}
		}
		f.store.mu.RUnlock()

		if existing != nil && !needMeta {
			f.store.mu.Lock()
			existing.Gone = false
			f.store.mu.Unlock()
			return nil
		}

		info, err := d.Info()
		if err != nil {
			return nil
		}
		kind := "photo"
		_, show := showExts[ext]
		if isVid {
			kind = "video"
			show = true
		}
		mtime := info.ModTime().UnixMilli()
		ino := statInode(info)

		var meta MediaMeta
		if isVid && probeMeta {
			meta, _ = probeFile(p)
		}

		f.store.mu.Lock()
		it := f.store.db.Items[id]
		if it == nil {
			it = &Item{
				ID:       id,
				Rel:      rel,
				Kind:     kind,
				Show:     show,
				Size:     info.Size(),
				Mtime:    mtime,
				Ino:      ino,
				NormName: normalizeName(d.Name()),
			}
			f.store.db.Items[id] = it
		} else {
			if it.Size != info.Size() || it.Mtime != mtime {
				it.Sfp = ""
				it.SfpK = ""
				it.Sha = ""
				it.VF = nil
			}
			it.Size = info.Size()
			it.Mtime = mtime
			it.Ino = ino
			it.NormName = normalizeName(d.Name())
		}
		if isVid && probeMeta {
			it.Dur = meta.Dur
			it.W = meta.W
			it.H = meta.H
			it.Codec = meta.Codec
		}
		it.Gone = false
		f.store.mu.Unlock()
		return nil
	})
	if err != nil {
		f.scanMu.Lock()
		f.lastErr = err.Error()
		f.scanMu.Unlock()
		return err
	}

	// Mark missing source items as gone, unless the scan found nothing at all
	// (protects progress if the drive looks empty during a mount glitch).
	f.store.mu.Lock()
	var movedItems []*Item
	for _, it := range f.store.db.Items {
		if it.How == "move" && it.Dest != "" && it.MovedName != "" {
			movedItems = append(movedItems, it)
		}
	}
	if len(foundIDs) > 0 {
		for _, it := range f.store.db.Items {
			if it.How == "move" {
				continue
			}
			if _, ok := foundIDs[it.ID]; !ok {
				it.Gone = true
			}
		}
	} else if len(f.store.db.Items) > 0 && len(movedItems) == 0 {
		fmt.Fprintf(os.Stderr, "scan warning: no media found under %s; keeping existing index\n", f.store.root)
	}
	f.store.mu.Unlock()

	// Verify moved items still exist in kept/ or removable/.
	for _, it := range movedItems {
		if _, serr := os.Stat(f.MovedPath(it)); serr != nil && errors.Is(serr, os.ErrNotExist) {
			f.store.mu.Lock()
			it.Gone = true
			f.store.mu.Unlock()
		} else {
			f.store.mu.Lock()
			it.Gone = false
			f.store.mu.Unlock()
		}
	}

	if err := f.store.Flush(); err != nil {
		f.scanMu.Lock()
		f.lastErr = err.Error()
		f.scanMu.Unlock()
		return err
	}
	return nil
}

func statInode(info fs.FileInfo) string {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return fmt.Sprintf("%d:%d", st.Dev, st.Ino)
	}
	return ""
}

func freePath(p string) string {
	dir := filepath.Dir(p)
	base := filepath.Base(p)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	cand := p
	for i := 1; ; i++ {
		if _, err := os.Lstat(cand); errors.Is(err, os.ErrNotExist) {
			return cand
		}
		cand = filepath.Join(dir, fmt.Sprintf("%s_%d%s", stem, i, ext))
	}
}

func copyVerified(from, to string, st os.FileInfo) error {
	src, err := os.Open(from)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	buf := make([]byte, 256<<10)
	if _, err := io.CopyBuffer(dst, src, buf); err != nil {
		dst.Close()
		_ = os.Remove(to)
		return err
	}
	if err := dst.Sync(); err != nil {
		dst.Close()
		_ = os.Remove(to)
		return err
	}
	if err := dst.Close(); err != nil {
		_ = os.Remove(to)
		return err
	}
	dstInfo, err := os.Stat(to)
	if err != nil || dstInfo.Size() != st.Size() {
		_ = os.Remove(to)
		return errors.New("copy verification failed (size mismatch)")
	}
	_ = os.Chtimes(to, st.ModTime(), st.ModTime())
	return nil
}

// relocate moves (or copies when CopyKeep && to == "kept") a file FLAT into
// <root>/kept/<basename> or <root>/removable/<basename>.
func (f *FSManager) relocate(it *Item, to string) error {
	if !f.store.IsMounted() {
		return errors.New("storage drive is not mounted")
	}
	src := f.OrigPath(it)
	st, err := os.Stat(src)
	if err != nil {
		return err
	}
	destDir := f.DestDir(to)
	relTarget := filepath.Base(filepath.FromSlash(it.Rel))
	if f.cfg.PreserveDirs {
		relTarget = filepath.FromSlash(it.Rel)
	}
	destPath := freePath(filepath.Join(destDir, relTarget))
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	movedName := filepath.Base(destPath)
	if mr, merr := filepath.Rel(destDir, destPath); merr == nil {
		movedName = filepath.ToSlash(mr)
	}
	copyOnly := f.cfg.CopyKeep && to == "kept"

	if !copyOnly {
		if err := os.Rename(src, destPath); err == nil {
			f.store.mu.Lock()
			it.Dest = to
			it.MovedName = movedName
			it.How = "move"
			f.store.mu.Unlock()
			return nil
		} else if !errors.Is(err, syscall.EXDEV) {
			return err
		}
	}

	if err := copyVerified(src, destPath, st); err != nil {
		return err
	}
	how := "move"
	if copyOnly {
		how = "copy"
	}
	f.store.mu.Lock()
	it.Dest = to
	it.MovedName = movedName
	it.How = how
	f.store.mu.Unlock()

	if !copyOnly {
		// Record move before deleting original.
		if err := f.store.Flush(); err != nil {
			_ = os.Remove(destPath)
			f.store.mu.Lock()
			it.Dest, it.MovedName, it.How = "", "", ""
			f.store.mu.Unlock()
			return err
		}
		if err := os.Remove(src); err != nil {
			_ = os.Remove(destPath)
			f.store.mu.Lock()
			it.Dest, it.MovedName, it.How = "", "", ""
			f.store.mu.Unlock()
			return err
		}
	}
	return nil
}

// unmove restores a flat-moved file back to its exact original subdirectory.
func (f *FSManager) unmove(it *Item) error {
	if it.Dest == "" {
		return nil
	}
	if !f.store.IsMounted() {
		return errors.New("storage drive is not mounted")
	}
	moved := f.MovedPath(it)
	if it.How == "copy" {
		if err := os.Remove(moved); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	} else {
		orig := freePath(f.OrigPath(it))
		if err := os.MkdirAll(filepath.Dir(orig), 0o755); err != nil {
			return err
		}
		if err := os.Rename(moved, orig); err != nil {
			if !errors.Is(err, syscall.EXDEV) {
				return err
			}
			st, serr := os.Stat(moved)
			if serr != nil {
				return serr
			}
			if cerr := copyVerified(moved, orig, st); cerr != nil {
				return cerr
			}
			if rerr := os.Remove(moved); rerr != nil {
				return rerr
			}
		}
		// Clean up empty subdirs left inside kept/ or removable/ when preserve-dirs is on.
		if f.cfg.PreserveDirs {
			stopDir := filepath.Clean(f.DestDir(it.Dest))
			for dir := filepath.Dir(moved); dir != stopDir && inside(dir, stopDir); dir = filepath.Dir(dir) {
				if os.Remove(dir) != nil {
					break
				}
			}
		}
		// If collision forced a different name on restore, update Rel to match disk.
		if newRel, rerr := filepath.Rel(f.store.root, orig); rerr == nil {
			f.store.mu.Lock()
			it.Rel = filepath.ToSlash(newRel)
			f.store.mu.Unlock()
		}
	}
	f.store.mu.Lock()
	it.Dest = ""
	it.MovedName = ""
	it.How = ""
	f.store.mu.Unlock()
	return nil
}

func (f *FSManager) MoveItems(ids []string, to string) []map[string]any {
	if len(ids) > 200 {
		ids = ids[:200]
	}
	results := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		f.store.mu.RLock()
		it := f.store.db.Items[id]
		f.store.mu.RUnlock()
		if it == nil {
			continue
		}
		f.busyMu.Lock()
		if f.busy[id] {
			f.busyMu.Unlock()
			results = append(results, map[string]any{"id": id, "error": "Still working on this file"})
			continue
		}
		f.busy[id] = true
		f.busyMu.Unlock()

		var opErr error
		switch to {
		case "back":
			if it.Dest != "" {
				opErr = f.unmove(it)
			}
		case "seen":
			// mark seen only
		case "kept", "removable":
			if it.Dest != "" && it.Dest != to {
				opErr = f.unmove(it)
			}
			if opErr == nil && it.Dest == "" {
				opErr = f.relocate(it, to)
			}
		}

		f.busyMu.Lock()
		delete(f.busy, id)
		f.busyMu.Unlock()

		if opErr != nil {
			results = append(results, map[string]any{"id": id, "error": friendlyFSErr(opErr)})
			continue
		}

		f.store.mu.Lock()
		now := time.Now().UnixMilli()
		if it.Seen == 0 {
			it.Seen = now
		}
		it.LastSeen = now
		bmc := f.store.bmCountsLocked()
		v := f.store.ViewLocked(it, bmc[it.ID])
		f.store.mu.Unlock()

		results = append(results, structToMap(v))
	}
	_ = f.store.Flush()
	return results
}

func friendlyFSErr(err error) string {
	if errors.Is(err, syscall.EROFS) || errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) {
		return fmt.Sprintf("Cannot write to HDD (%v): drive may be read-only or lacking permission.", err)
	}
	return err.Error()
}
