package main

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"math/bits"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type JobView struct {
	Running bool   `json:"running"`
	Stage   string `json:"stage"`
	Done    int    `json:"done"`
	Total   int    `json:"total"`
	Msg     string `json:"msg"`
	Error   string `json:"error,omitempty"`
}

type Deduper struct {
	store *Store
	fs    *FSManager

	mu   sync.Mutex
	job  JobView
	stop atomic.Bool
}

func NewDeduper(store *Store, fs *FSManager) *Deduper {
	return &Deduper{store: store, fs: fs}
}

func (d *Deduper) Status() JobView {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.job
}

func (d *Deduper) Stop() {
	d.stop.Store(true)
}

func (d *Deduper) setJob(fn func(*JobView)) {
	d.mu.Lock()
	fn(&d.job)
	d.mu.Unlock()
}

func (d *Deduper) Start(fullHash bool, visual bool) error {
	d.mu.Lock()
	if d.job.Running {
		d.mu.Unlock()
		return errors.New("a duplicate scan is already running")
	}
	d.stop.Store(false)
	d.job = JobView{Running: true, Stage: "grouping"}
	d.mu.Unlock()

	go func() {
		err := d.Run(fullHash, visual)
		d.setJob(func(j *JobView) {
			j.Running = false
			j.Stage = "done"
			if err != nil {
				j.Error = err.Error()
			}
		})
	}()
	return nil
}

// Run executes multi-tier physical duplicate detection:
//  1. identical: exact size -> 5x64KB sampled SHA-1 -> optional full SHA-256
//  2. same-video (only if cached VF frame hashes exist from laptop ffmpeg pass)
//  3. same-params: same duration (+-1.0s) and same resolution (w x h)
//  4. similar-name: same normalized name (>=4 chars) + (duration +-2.0s or size +-5%)
func (d *Deduper) Run(fullHash bool, visual bool) error {
	if !d.store.IsMounted() {
		return errors.New("storage drive is not mounted")
	}
	d.store.mu.RLock()
	all := d.store.ListItemsLocked()
	items := make([]*Item, 0, len(all))
	for _, it := range all {
		if it.Dest != "removable" {
			items = append(items, it)
		}
	}
	d.store.mu.RUnlock()

	var groups []DupGroup

	// --- Tier 1: Identical bytes ---
	bySize := make(map[int64][]*Item)
	for _, it := range items {
		bySize[it.Size] = append(bySize[it.Size], it)
	}
	var sizeCands [][]*Item
	totalCands := 0
	for _, g := range bySize {
		if len(g) > 1 {
			sizeCands = append(sizeCands, g)
			totalCands += len(g)
		}
	}
	d.setJob(func(j *JobView) {
		j.Stage = "hashing"
		j.Done = 0
		j.Total = totalCands
	})

	for _, g := range sizeCands {
		if d.stop.Load() {
			return errors.New("stopped")
		}
		bySfp := make(map[string][]*Item)
		var bmu sync.Mutex
		if err := runPool(len(g), 2, &d.stop, func(idx int) {
			it := g[idx]
			p := d.fs.CurrentPath(it)
			st, err := os.Stat(p)
			if err != nil {
				return
			}
			key := fmt.Sprintf("%d:%d", st.Size(), st.ModTime().UnixMilli())
			d.store.mu.RLock()
			sfp := it.Sfp
			sfpK := it.SfpK
			d.store.mu.RUnlock()

			if sfpK != key || sfp == "" {
				d.setJob(func(j *JobView) { j.Msg = filepath.Base(it.Rel) })
				fp, ferr := sampledHash(p, st.Size())
				if ferr != nil {
					return
				}
				sfp = fp
				d.store.mu.Lock()
				it.Sfp = fp
				it.SfpK = key
				it.Sha = ""
				it.Ino = statInode(st)
				d.store.mu.Unlock()
			}
			bmu.Lock()
			bySfp[sfp] = append(bySfp[sfp], it)
			bmu.Unlock()
			d.setJob(func(j *JobView) { j.Done++ })
		}); err != nil {
			return err
		}

		for _, bucket := range bySfp {
			if len(bucket) < 2 {
				continue
			}
			if !fullHash {
				ids := make([]string, 0, len(bucket))
				for _, it := range bucket {
					ids = append(ids, it.ID)
				}
				groups = append(groups, DupGroup{
					Kind: "identical",
					Note: "same size and 5 sampled windows (SHA-1)",
					IDs:  ids,
				})
				continue
			}
			bySha := make(map[string][]*Item)
			var smu sync.Mutex
			if err := runPool(len(bucket), 2, &d.stop, func(idx int) {
				it := bucket[idx]
				d.store.mu.RLock()
				sha := it.Sha
				d.store.mu.RUnlock()
				if sha == "" {
					d.setJob(func(j *JobView) { j.Msg = "SHA-256 " + filepath.Base(it.Rel) })
					h, herr := sha256File(d.fs.CurrentPath(it))
					if herr != nil {
						return
					}
					sha = h
					d.store.mu.Lock()
					it.Sha = h
					d.store.mu.Unlock()
				}
				smu.Lock()
				bySha[sha] = append(bySha[sha], it)
				smu.Unlock()
			}); err != nil {
				return err
			}
			for _, h := range bySha {
				if len(h) > 1 {
					ids := make([]string, 0, len(h))
					for _, it := range h {
						ids = append(ids, it.ID)
					}
					groups = append(groups, DupGroup{
						Kind: "identical",
						Note: "byte-for-byte identical (SHA-256)",
						IDs:  ids,
					})
				}
			}
		}
	}

	// Track non-keepers from identical groups so higher tiers don't redundantly re-flag them.
	nonKeep := make(map[string]struct{})
	for _, g := range groups {
		keeper := d.pickKeeper(g.IDs, false)
		for _, id := range g.IDs {
			if id != keeper {
				nonKeep[id] = struct{}{}
			}
		}
	}

	// --- Tier 2: Probe missing video metadata with pure-Go parser ---
	var vids []*Item
	for _, it := range items {
		if it.Kind == "video" {
			if _, skip := nonKeep[it.ID]; !skip {
				vids = append(vids, it)
			}
		}
	}
	var toProbe []*Item
	for _, it := range vids {
		d.store.mu.RLock()
		dur := it.Dur
		d.store.mu.RUnlock()
		if dur == 0 {
			toProbe = append(toProbe, it)
		}
	}
	if len(toProbe) > 0 {
		d.setJob(func(j *JobView) {
			j.Stage = "probing"
			j.Done = 0
			j.Total = len(toProbe)
		})
		if err := runPool(len(toProbe), 2, &d.stop, func(idx int) {
			it := toProbe[idx]
			d.setJob(func(j *JobView) { j.Msg = filepath.Base(it.Rel) })
			meta, _ := probeFile(d.fs.CurrentPath(it))
			d.store.mu.Lock()
			it.Dur = meta.Dur
			it.W = meta.W
			it.H = meta.H
			it.Codec = meta.Codec
			d.store.mu.Unlock()
			d.setJob(func(j *JobView) { j.Done++ })
		}); err != nil {
			return err
		}
	}

	// --- Tier 2b & 3: Duration clusters -> visual frame match (if cached) or same-params ---
	d.setJob(func(j *JobView) {
		j.Stage = "comparing"
		j.Done = 0
		j.Total = len(vids)
		j.Msg = "duration + resolution + name"
	})

	var durVids []*Item
	d.store.mu.RLock()
	for _, it := range vids {
		if it.Dur > 0 {
			durVids = append(durVids, it)
		}
	}
	d.store.mu.RUnlock()
	sort.Slice(durVids, func(i, j int) bool { return durVids[i].Dur < durVids[j].Dur })

	var clusters [][]*Item
	var cl []*Item
	for _, it := range durVids {
		if len(cl) > 0 && it.Dur-cl[len(cl)-1].Dur <= 1.0 {
			cl = append(cl, it)
		} else {
			if len(cl) > 1 {
				clusters = append(clusters, cl)
			}
			cl = []*Item{it}
		}
	}
	if len(cl) > 1 {
		clusters = append(clusters, cl)
	}

	hasAnyVF := false
	for _, c := range clusters {
		sameUF := newUF(len(c))
		paramsUF := newUF(len(c))
		for i := 0; i < len(c); i++ {
			for j := i + 1; j < len(c); j++ {
				if len(c[i].VF) > 0 && len(c[j].VF) > 0 {
					hasAnyVF = true
					v := frameVerdict(c[i].VF, c[j].VF)
					if v == "same" {
						sameUF.join(i, j)
						continue
					}
					if v == "different" {
						continue
					}
				}
				// Physical parameters fallback: same duration (+-1s) + same non-zero resolution.
				if c[i].W > 0 && c[i].H > 0 && c[i].W == c[j].W && c[i].H == c[j].H && math.Abs(c[i].Dur-c[j].Dur) <= 1.0 {
					paramsUF.join(i, j)
				}
			}
		}
		inSame := make(map[int]bool)
		for _, comp := range sameUF.comps() {
			if len(comp) > 1 {
				ids := make([]string, 0, len(comp))
				for _, k := range comp {
					inSame[k] = true
					ids = append(ids, c[k].ID)
				}
				groups = append(groups, DupGroup{
					Kind: "same-video",
					Note: "same picture in sampled frames, different encoding",
					IDs:  ids,
				})
			}
		}
		for _, comp := range paramsUF.comps() {
			var ids []string
			for _, k := range comp {
				if !inSame[k] {
					ids = append(ids, c[k].ID)
				}
			}
			if len(ids) > 1 {
				groups = append(groups, DupGroup{
					Kind: "same-params",
					Note: "same length (±1s) and resolution",
					IDs:  ids,
				})
			}
		}
	}

	// --- Tier 4: Normalized filename + (duration ±2s OR size ±5%) ---
	paired := make(map[string]bool)
	for _, g := range groups {
		for _, id := range g.IDs {
			paired[id] = true
		}
	}
	byName := make(map[string][]*Item)
	for _, it := range items {
		if _, skip := nonKeep[it.ID]; skip {
			continue
		}
		n := it.NormName
		if n == "" {
			n = normalizeName(it.Rel)
			d.store.mu.Lock()
			it.NormName = n
			d.store.mu.Unlock()
		}
		if len(n) >= 4 {
			byName[n] = append(byName[n], it)
		}
	}
	for _, g := range byName {
		if len(g) < 2 {
			continue
		}
		u := newUF(len(g))
		for i := 0; i < len(g); i++ {
			for j := i + 1; j < len(g); j++ {
				if paired[g[i].ID] && paired[g[j].ID] {
					continue
				}
				durMatch := g[i].Dur > 0 && g[j].Dur > 0 && math.Abs(g[i].Dur-g[j].Dur) <= 2.0
				maxSz := math.Max(float64(g[i].Size), float64(g[j].Size))
				sizeMatch := maxSz > 0 && math.Abs(float64(g[i].Size-g[j].Size))/maxSz <= 0.05
				if durMatch || sizeMatch {
					u.join(i, j)
				}
			}
		}
		for _, comp := range u.comps() {
			if len(comp) > 1 {
				ids := make([]string, 0, len(comp))
				for _, k := range comp {
					ids = append(ids, g[k].ID)
				}
				groups = append(groups, DupGroup{
					Kind: "similar-name",
					Note: "similar filename and size/duration",
					IDs:  ids,
				})
			}
		}
	}

	// --- Commit flags and keepers ---
	d.setJob(func(j *JobView) { j.Stage = "saving"; j.Msg = "" })
	d.store.mu.Lock()
	for _, it := range d.store.db.Items {
		it.DG, it.DK, it.DOf = "", "", ""
	}
	out := make([]DupGroup, 0, len(groups))
	for idx, g := range groups {
		gid := fmt.Sprintf("g-%d", idx+1)
		keep := d.pickKeeperLocked(g.IDs, g.Kind != "identical")
		for _, id := range g.IDs {
			m := d.store.db.Items[id]
			if m == nil {
				continue
			}
			if m.DG == "" {
				m.DG = gid
			}
			if id != keep && m.DOf == "" {
				m.DOf = keep
				m.DK = g.Kind
			}
		}
		g.ID = gid
		g.Keep = keep
		out = append(out, g)
	}
	// Flatten transitive duplicate pointers.
	for _, it := range d.store.db.Items {
		for k := 0; k < 8 && it.DOf != "" && d.store.db.Items[it.DOf] != nil && d.store.db.Items[it.DOf].DOf != ""; k++ {
			it.DOf = d.store.db.Items[it.DOf].DOf
		}
	}
	var reclaim int64
	sum := DedupeSummary{
		At:       time.Now().UnixMilli(),
		FullHash: fullHash,
		Visual:   visual || hasAnyVF,
	}
	for _, g := range out {
		switch g.Kind {
		case "identical":
			sum.Identical++
			k := d.store.db.Items[g.Keep]
			for _, id := range g.IDs {
				m := d.store.db.Items[id]
				if id != g.Keep && m != nil && (k == nil || m.Ino == "" || m.Ino != k.Ino) {
					reclaim += m.Size
				}
			}
		case "same-video":
			sum.SameVideo++
		case "same-params":
			sum.SameParams++
		case "similar-name":
			sum.SimilarName++
		}
	}
	sum.Reclaim = reclaim
	d.store.db.Groups = out
	d.store.db.Dedupe = &sum
	d.store.mu.Unlock()

	return d.store.Flush()
}

func (d *Deduper) pickKeeper(ids []string, byQuality bool) string {
	d.store.mu.RLock()
	defer d.store.mu.RUnlock()
	return d.pickKeeperLocked(ids, byQuality)
}

func (d *Deduper) pickKeeperLocked(ids []string, byQuality bool) string {
	if len(ids) == 0 {
		return ""
	}
	mem := make([]*Item, 0, len(ids))
	for _, id := range ids {
		if it := d.store.db.Items[id]; it != nil {
			mem = append(mem, it)
		}
	}
	if len(mem) == 0 {
		return ids[0]
	}
	sort.Slice(mem, func(i, j int) bool {
		a, b := mem[i], mem[j]
		ak, bk := a.Dest == "kept", b.Dest == "kept"
		if ak != bk {
			return ak
		}
		if byQuality {
			ap, bp := a.W*a.H, b.W*b.H
			if ap != bp {
				return ap > bp
			}
			if a.Size != b.Size {
				return a.Size > b.Size
			}
		} else {
			da, db := strings.Count(a.Rel, "/"), strings.Count(b.Rel, "/")
			if da != db {
				return da < db
			}
		}
		if a.Mtime != b.Mtime {
			return a.Mtime < b.Mtime
		}
		return naturalLess(a.Rel, b.Rel)
	})
	return mem[0].ID
}

func sampledHash(path string, size int64) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha1.New()
	_, _ = h.Write([]byte(strconv.FormatInt(size, 10)))
	const W int64 = 65536
	buf := make([]byte, W)
	for _, pct := range []float64{0, 0.25, 0.5, 0.75, 1.0} {
		off := int64(math.Floor(float64(size-W) * pct))
		if off < 0 {
			off = 0
		}
		n := size - off
		if n > W {
			n = W
		}
		if n <= 0 {
			continue
		}
		got, err := f.ReadAt(buf[:n], off)
		if err != nil && err != io.EOF {
			return "", err
		}
		_, _ = h.Write(buf[:got])
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 256<<10)
	if _, err := io.CopyBuffer(h, f, buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func frameVerdict(a, b []string) string {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	valid, bad := 0, 0
	for i := 0; i < n; i++ {
		if a[i] == "" || b[i] == "" {
			continue
		}
		va, ea := strconv.ParseUint(a[i], 16, 64)
		vb, eb := strconv.ParseUint(b[i], 16, 64)
		if ea != nil || eb != nil {
			continue
		}
		valid++
		if bits.OnesCount64(va^vb) > 10 {
			bad++
		}
	}
	if valid < 3 {
		return "unknown"
	}
	if bad == 0 {
		return "same"
	}
	return "different"
}

func runPool(n, workers int, stop *atomic.Bool, fn func(idx int)) error {
	if n == 0 {
		return nil
	}
	if workers < 1 {
		workers = 1
	}
	if workers > n {
		workers = n
	}
	var next atomic.Int64
	var wg sync.WaitGroup
	var stopped atomic.Bool
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for {
				if stop != nil && stop.Load() {
					stopped.Store(true)
					return
				}
				i := int(next.Add(1) - 1)
				if i >= n {
					return
				}
				fn(i)
			}
		}()
	}
	wg.Wait()
	if stopped.Load() {
		return errors.New("stopped")
	}
	return nil
}

type unionFind struct{ p []int }

func newUF(n int) *unionFind {
	p := make([]int, n)
	for i := range p {
		p[i] = i
	}
	return &unionFind{p: p}
}

func (u *unionFind) find(x int) int {
	for u.p[x] != x {
		u.p[x] = u.p[u.p[x]]
		x = u.p[x]
	}
	return x
}

func (u *unionFind) join(a, b int) {
	u.p[u.find(a)] = u.find(b)
}

func (u *unionFind) comps() [][]int {
	m := make(map[int][]int)
	for i := range u.p {
		r := u.find(i)
		m[r] = append(m[r], i)
	}
	out := make([][]int, 0, len(m))
	for _, g := range m {
		out = append(out, g)
	}
	return out
}
