package main

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	indexVersion = 2
	defaultKeep  = "kept"
	defaultRm    = "removable"
)

type Store struct {
	mu       sync.RWMutex
	root     string
	dataDir  string
	idxPath  string
	db       IndexDB
	dirty    bool
	timer    *time.Timer
	writeMu  sync.Mutex
	mountChk func(string) (bool, error)
}

type IndexDB struct {
	Version   int                 `json:"version"`
	RootLabel string              `json:"rootLabel"`
	Last      string              `json:"last,omitempty"`
	Items     map[string]*Item    `json:"items"`
	Bookmarks map[string]*Bookmark `json:"bookmarks"`
	Groups    []DupGroup          `json:"groups,omitempty"`
	Dedupe    *DedupeSummary      `json:"dedupe,omitempty"`
}

type Item struct {
	ID         string   `json:"id"`
	Rel        string   `json:"rel"`                 // portable path relative to root (forward slashes)
	Dest       string   `json:"dest,omitempty"`      // "" | "kept" | "removable"
	MovedName  string   `json:"movedName,omitempty"` // flat filename inside kept/ or removable/
	How        string   `json:"how,omitempty"`       // "" | "move" | "copy"
	Kind       string   `json:"kind"`                // "video" | "photo"
	Show       bool     `json:"show"`
	Size       int64    `json:"size"`
	Mtime      int64    `json:"mtime"` // milliseconds since epoch
	Ino        string   `json:"ino,omitempty"`
	Dur        float64  `json:"dur,omitempty"`   // seconds; -1 = unreadable
	W          int      `json:"w,omitempty"`
	H          int      `json:"h,omitempty"`
	Codec      string   `json:"codec,omitempty"`
	NormName   string   `json:"normName,omitempty"`
	Sfp        string   `json:"sfp,omitempty"`
	SfpK       string   `json:"sfpK,omitempty"`
	Sha        string   `json:"sha,omitempty"`
	VF         []string `json:"vf,omitempty"` // optional laptop ffmpeg frame hashes
	Seen       int64    `json:"seen,omitempty"`
	NP         bool     `json:"np,omitempty"`
	Pos        float64  `json:"pos,omitempty"` // playback resume seconds
	WatchCount int      `json:"watchCount,omitempty"`
	LastSeen   int64    `json:"lastSeen,omitempty"`
	Gone       bool     `json:"gone,omitempty"`
	DG         string   `json:"dg,omitempty"`
	DK         string   `json:"dk,omitempty"`
	DOf        string   `json:"dOf,omitempty"`
}

type Bookmark struct {
	ID     string  `json:"id"`
	ItemID string  `json:"itemId"`
	T      float64 `json:"t"`
	Note   string  `json:"note,omitempty"`
	At     int64   `json:"at"`
}

type DupGroup struct {
	ID   string   `json:"id"`
	Kind string   `json:"kind"` // identical | same-video | same-params | similar-name
	Note string   `json:"note"`
	IDs  []string `json:"ids"`
	Keep string   `json:"keep"`
}

type DedupeSummary struct {
	At          int64 `json:"at"`
	Identical   int   `json:"identical"`
	SameVideo   int   `json:"sameVideo"`
	SameParams  int   `json:"sameParams"`
	SimilarName int   `json:"similarName"`
	Reclaim     int64 `json:"reclaim"`
	FullHash    bool  `json:"fullHash"`
	Visual      bool  `json:"visual"`
}

type Stats struct {
	Total      int   `json:"total"`
	Seen       int   `json:"seen"`
	Kept       int   `json:"kept"`
	Rm         int   `json:"rm"`
	NP         int   `json:"np"`
	Dup        int   `json:"dup"`
	Bookmarked int   `json:"bookmarked"`
	Thumbs     int   `json:"thumbs"`
	KeptBytes  int64 `json:"keptBytes"`
	RmBytes    int64 `json:"rmBytes"`
	TotalBytes int64 `json:"totalBytes"`
}

type ItemView struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	Dir        string  `json:"dir"`
	Rel        string  `json:"rel"`
	Kind       string  `json:"kind"`
	Show       bool    `json:"show"`
	Size       int64   `json:"size"`
	Mtime      int64   `json:"mtime"`
	Dur        float64 `json:"dur,omitempty"`
	W          int     `json:"w,omitempty"`
	H          int     `json:"h,omitempty"`
	Codec      string  `json:"codec,omitempty"`
	Seen       bool    `json:"seen"`
	NP         bool    `json:"np"`
	Fav        bool    `json:"fav"`
	Rm         bool    `json:"rm"`
	MovedName  string  `json:"movedName,omitempty"`
	Pos        float64 `json:"pos,omitempty"`
	WatchCount int     `json:"watchCount,omitempty"`
	BmCount    int     `json:"bmCount,omitempty"`
	HasThumb   bool    `json:"hasThumb,omitempty"`
	DG         string  `json:"dg,omitempty"`
	DK         string  `json:"dk,omitempty"`
	DOf        string  `json:"dOf,omitempty"`
}

func itemIDFromRel(rel string) string {
	sum := sha1.Sum([]byte(filepath.ToSlash(rel)))
	return hex.EncodeToString(sum[:])[:12]
}

func NewStore(root, dataDir string, requireMount bool) *Store {
	label := filepath.Base(filepath.Clean(root))
	if label == "" || label == "." || label == "/" {
		label = "archive"
	}
	s := &Store{
		root:    filepath.Clean(root),
		dataDir: filepath.Clean(dataDir),
		idxPath: filepath.Join(filepath.Clean(dataDir), "index.json"),
		db: IndexDB{
			Version:   indexVersion,
			RootLabel: label,
			Items:     make(map[string]*Item),
			Bookmarks: make(map[string]*Bookmark),
		},
	}
	if requireMount {
		s.mountChk = isRealMount
	} else {
		s.mountChk = func(string) (bool, error) { return true, nil }
	}
	return s
}

func (s *Store) IsMounted() bool {
	okRoot, err := s.mountChk(s.root)
	if err != nil || !okRoot {
		return false
	}
	okData, err := s.mountChk(s.dataDir)
	return err == nil && okData
}

// isRealMount checks /proc/mounts on Linux to ensure target is on a mounted
// filesystem rather than an empty overlay/rootfs mountpoint directory.
func isRealMount(target string) (bool, error) {
	if runtime.GOOS != "linux" {
		st, err := os.Stat(target)
		return err == nil && st.IsDir(), err
	}
	data, err := os.ReadFile("/proc/mounts")
	if err != nil {
		// Fallback to stat if /proc/mounts is unavailable.
		st, serr := os.Stat(target)
		return serr == nil && st.IsDir(), serr
	}
	clean := filepath.Clean(target)
	if resolved, rerr := filepath.EvalSymlinks(clean); rerr == nil {
		clean = resolved
	}
	bestLen := -1
	bestFS := ""
	bestMount := ""
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		mp := unescapeMount(fields[1])
		fsType := fields[2]
		if clean == mp || strings.HasPrefix(clean, strings.TrimSuffix(mp, "/")+"/") {
			if len(mp) > bestLen {
				bestLen = len(mp)
				bestMount = mp
				bestFS = fsType
			}
		}
	}
	if bestLen < 0 {
		return false, errors.New("mountpoint not found")
	}
	// Reject rootfs / overlay / tmpfs if target is under /mnt/...
	if strings.HasPrefix(clean, "/mnt/") && (bestMount == "/" || bestFS == "overlay" || bestFS == "rootfs" || bestFS == "tmpfs" || bestFS == "squashfs") {
		return false, fmt.Errorf("%s is on %s (%s), not an external mount", clean, bestMount, bestFS)
	}
	st, err := os.Stat(clean)
	return err == nil && st.IsDir(), err
}

func unescapeMount(s string) string {
	r := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	return r.Replace(s)
}

func (s *Store) Load() error {
	if !s.IsMounted() {
		return fmt.Errorf("storage root %s is not mounted", s.root)
	}
	b, err := os.ReadFile(s.idxPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// Try backup if main index vanished.
			b, err = os.ReadFile(s.idxPath + ".bak")
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return nil
				}
				return err
			}
		} else {
			return err
		}
	}
	var loaded IndexDB
	if err := json.Unmarshal(b, &loaded); err != nil {
		// Fall back to backup on corrupt JSON.
		bak, berr := os.ReadFile(s.idxPath + ".bak")
		if berr != nil {
			return fmt.Errorf("parse index.json: %w", err)
		}
		if jerr := json.Unmarshal(bak, &loaded); jerr != nil {
			return fmt.Errorf("parse index.json and backup: %w", err)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if loaded.Items == nil {
		loaded.Items = make(map[string]*Item)
	}
	if loaded.Bookmarks == nil {
		loaded.Bookmarks = make(map[string]*Bookmark)
	}
	if loaded.RootLabel == "" {
		loaded.RootLabel = filepath.Base(s.root)
	}
	loaded.Version = indexVersion
	s.db = loaded
	return nil
}

func (s *Store) ScheduleSave() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dirty = true
	if s.timer != nil {
		s.timer.Stop()
	}
	s.timer = time.AfterFunc(2*time.Second, func() {
		if err := s.Flush(); err != nil {
			fmt.Fprintf(os.Stderr, "index save failed: %v\n", err)
		}
	})
}

func (s *Store) Flush() error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if !s.IsMounted() {
		return fmt.Errorf("refusing to write index: %s is not mounted", s.root)
	}
	s.mu.Lock()
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	data, err := json.Marshal(&s.db)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	s.dirty = false
	s.mu.Unlock()

	if err := os.MkdirAll(s.dataDir, 0o755); err != nil {
		return err
	}
	tmp := s.idxPath + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if _, err := os.Stat(s.idxPath); err == nil {
		_ = os.Rename(s.idxPath, s.idxPath+".bak")
	}
	if err := os.Rename(tmp, s.idxPath); err != nil {
		return err
	}
	matchOwner(s.dataDir, s.idxPath)
	return nil
}

// matchOwner copies the UID/GID of refDir onto path when running as root,
// so files created by the OpenWrt router remain writable by the laptop user
// when the USB HDD is moved between machines.
func matchOwner(refDir, path string) {
	if os.Geteuid() != 0 {
		return
	}
	info, err := os.Stat(refDir)
	if err != nil {
		return
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || (st.Uid == 0 && st.Gid == 0) {
		return
	}
	_ = os.Lchown(path, int(st.Uid), int(st.Gid))
}

func (s *Store) ThumbsDir() string {
	return filepath.Join(s.dataDir, "thumbs")
}

func (s *Store) ThumbPath(id string) string {
	return filepath.Join(s.ThumbsDir(), id+".jpg")
}

func (s *Store) hasThumb(id string) bool {
	if !safeID(id) {
		return false
	}
	st, err := os.Stat(s.ThumbPath(id))
	return err == nil && st.Size() > 0
}

func safeID(id string) bool {
	if len(id) == 0 || len(id) > 32 {
		return false
	}
	for _, r := range id {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F') || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

func (s *Store) bmCountsLocked() map[string]int {
	m := make(map[string]int)
	for _, b := range s.db.Bookmarks {
		m[b.ItemID]++
	}
	return m
}

func (s *Store) StatsLocked() Stats {
	var st Stats
	bmItems := make(map[string]struct{})
	for _, b := range s.db.Bookmarks {
		bmItems[b.ItemID] = struct{}{}
	}
	for _, it := range s.db.Items {
		if it.Gone {
			continue
		}
		st.Total++
		st.TotalBytes += it.Size
		if it.Seen > 0 {
			st.Seen++
		}
		if it.Dest == "kept" {
			st.Kept++
			st.KeptBytes += it.Size
		}
		if it.Dest == "removable" {
			st.Rm++
			st.RmBytes += it.Size
		}
		if it.NP {
			st.NP++
		}
		if it.DOf != "" && it.Dest == "" {
			st.Dup++
		}
		if _, ok := bmItems[it.ID]; ok {
			st.Bookmarked++
		}
	}
	if ents, err := os.ReadDir(s.ThumbsDir()); err == nil {
		for _, e := range ents {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".jpg") {
				st.Thumbs++
			}
		}
	}
	return st
}

func (s *Store) Stats() Stats {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.StatsLocked()
}

func (s *Store) ViewLocked(it *Item, bmCount int) ItemView {
	rel := filepath.ToSlash(it.Rel)
	dir := filepath.ToSlash(filepath.Dir(filepath.FromSlash(rel)))
	if dir == "." {
		dir = ""
	}
	dur := it.Dur
	if dur < 0 {
		dur = 0
	}
	return ItemView{
		ID:         it.ID,
		Name:       filepath.Base(filepath.FromSlash(rel)),
		Dir:        dir,
		Rel:        rel,
		Kind:       it.Kind,
		Show:       it.Show,
		Size:       it.Size,
		Mtime:      it.Mtime,
		Dur:        dur,
		W:          it.W,
		H:          it.H,
		Codec:      it.Codec,
		Seen:       it.Seen > 0,
		NP:         it.NP,
		Fav:        it.Dest == "kept",
		Rm:         it.Dest == "removable",
		MovedName:  it.MovedName,
		Pos:        it.Pos,
		WatchCount: it.WatchCount,
		BmCount:    bmCount,
		HasThumb:   s.hasThumb(it.ID),
		DG:         it.DG,
		DK:         it.DK,
		DOf:        it.DOf,
	}
}

func (s *Store) ListViews() []ItemView {
	s.mu.RLock()
	defer s.mu.RUnlock()
	bmc := s.bmCountsLocked()
	out := make([]ItemView, 0, len(s.db.Items))
	for _, it := range s.db.Items {
		if it.Gone {
			continue
		}
		out = append(out, s.ViewLocked(it, bmc[it.ID]))
	}
	sort.Slice(out, func(i, j int) bool {
		return naturalLess(out[i].Rel, out[j].Rel)
	})
	return out
}

func (s *Store) ListItemsLocked() []*Item {
	out := make([]*Item, 0, len(s.db.Items))
	for _, it := range s.db.Items {
		if it.Gone {
			continue
		}
		out = append(out, it)
	}
	sort.Slice(out, func(i, j int) bool {
		return naturalLess(out[i].Rel, out[j].Rel)
	})
	return out
}

// naturalLess compares strings treating embedded digit runs numerically.
func naturalLess(a, b string) bool {
	ia, ib := 0, 0
	for ia < len(a) && ib < len(b) {
		ca, cb := a[ia], b[ib]
		if isDigit(ca) && isDigit(cb) {
			ea := ia
			for ea < len(a) && isDigit(a[ea]) {
				ea++
			}
			eb := ib
			for eb < len(b) && isDigit(b[eb]) {
				eb++
			}
			sa := strings.TrimLeft(a[ia:ea], "0")
			sb := strings.TrimLeft(b[ib:eb], "0")
			if len(sa) != len(sb) {
				return len(sa) < len(sb)
			}
			if sa != sb {
				return sa < sb
			}
			if ea-ia != eb-ib {
				return ea-ia < eb-ib
			}
			ia, ib = ea, eb
			continue
		}
		la, lb := toLowerASCII(ca), toLowerASCII(cb)
		if la != lb {
			return la < lb
		}
		ia++
		ib++
	}
	return len(a)-ia < len(b)-ib
}

func isDigit(b byte) bool       { return b >= '0' && b <= '9' }
func toLowerASCII(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + 32
	}
	return b
}
