package main

import (
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"
)

//go:embed web/home.html web/index.html web/manifest.json web/icon.svg
var webFS embed.FS

const (
	pinCookieName = "vb_pin"
	maxThumbBytes = 128 << 10
)

type Server struct {
	cfg    Config
	store  *Store
	fs     *FSManager
	dedupe *Deduper
	mux    *http.ServeMux
}

func NewServer(cfg Config, store *Store, fsm *FSManager, ddp *Deduper) *Server {
	s := &Server{
		cfg:    cfg,
		store:  store,
		fs:     fsm,
		dedupe: ddp,
		mux:    http.NewServeMux(),
	}
	s.routes()
	return s
}

func (s *Server) Handler() http.Handler {
	return s.authMiddleware(s.mux)
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /{$}", s.handlePage("web/home.html"))
	s.mux.HandleFunc("GET /review", s.handlePage("web/index.html"))
	s.mux.HandleFunc("GET /manifest.json", s.handleStatic("web/manifest.json", "application/manifest+json"))
	s.mux.HandleFunc("GET /icon.svg", s.handleStatic("web/icon.svg", "image/svg+xml"))

	s.mux.HandleFunc("GET /api/status", s.handleStatus)
	s.mux.HandleFunc("GET /api/stats", s.handleStats)
	s.mux.HandleFunc("GET /api/items", s.handleItems)
	s.mux.HandleFunc("GET /api/compare", s.handleCompare)
	s.mux.HandleFunc("POST /api/rescan", s.handleRescan)
	s.mux.HandleFunc("POST /api/seen/{id}", s.handleSeen)
	s.mux.HandleFunc("POST /api/progress/{id}", s.handleProgress)
	s.mux.HandleFunc("POST /api/move", s.handleMove)
	s.mux.HandleFunc("POST /api/dedupe/start", s.handleDedupeStart)
	s.mux.HandleFunc("POST /api/dedupe/stop", s.handleDedupeStop)
	s.mux.HandleFunc("GET /api/bookmarks", s.handleListBookmarks)
	s.mux.HandleFunc("POST /api/bookmarks", s.handleAddBookmark)
	s.mux.HandleFunc("DELETE /api/bookmarks/{id}", s.handleDelBookmark)
	s.mux.HandleFunc("GET /api/report", s.handleReport)

	s.mux.HandleFunc("GET /file/{id}", s.handleFile)
	s.mux.HandleFunc("GET /thumb/{id}", s.handleGetThumb)
	s.mux.HandleFunc("POST /api/thumb/{id}", s.handlePutThumb)
}

func (s *Server) authMiddleware(next http.Handler) http.Handler {
	if s.cfg.PIN == "" {
		return next
	}
	want := []byte(s.cfg.PIN)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/manifest.json" || r.URL.Path == "/icon.svg" {
			next.ServeHTTP(w, r)
			return
		}
		if ck, err := r.Cookie(pinCookieName); err == nil {
			if subtle.ConstantTimeCompare([]byte(ck.Value), want) == 1 {
				next.ServeHTTP(w, r)
				return
			}
		}
		if r.URL.Path == "/login" && r.Method == http.MethodPost {
			_ = r.ParseForm()
			got := r.FormValue("pin")
			if subtle.ConstantTimeCompare([]byte(got), want) == 1 {
				http.SetCookie(w, &http.Cookie{
					Name:     pinCookieName,
					Value:    s.cfg.PIN,
					Path:     "/",
					HttpOnly: true,
					SameSite: http.SameSiteLaxMode,
					MaxAge:   30 * 86400,
				})
				http.Redirect(w, r, "/", http.StatusSeeOther)
				return
			}
			time.Sleep(300 * time.Millisecond)
			s.servePinPage(w, "Wrong PIN. Try again.")
			return
		}
		if qpin := r.URL.Query().Get("pin"); qpin != "" {
			if subtle.ConstantTimeCompare([]byte(qpin), want) == 1 {
				http.SetCookie(w, &http.Cookie{
					Name:     pinCookieName,
					Value:    s.cfg.PIN,
					Path:     "/",
					HttpOnly: true,
					SameSite: http.SameSiteLaxMode,
					MaxAge:   30 * 86400,
				})
				http.Redirect(w, r, r.URL.Path, http.StatusSeeOther)
				return
			}
			time.Sleep(300 * time.Millisecond)
		}
		if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/file/") || strings.HasPrefix(r.URL.Path, "/thumb/") {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		s.servePinPage(w, "")
	})
}

func (s *Server) servePinPage(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusUnauthorized)
	errHTML := ""
	if msg != "" {
		errHTML = `<p style="color:#ff8a8a;margin-top:10px;font-size:14px">` + msg + `</p>`
	}
	_, _ = io.WriteString(w, `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><link rel="manifest" href="/manifest.json"><link rel="icon" href="/icon.svg" type="image/svg+xml"><title>Video Browser · Unlock</title><style>body{margin:0;min-height:100dvh;display:grid;place-items:center;background:#0a0a0e;color:#f5f5f7;font:15px/1.45 system-ui,-apple-system,"Segoe UI",sans-serif}.box{background:#15151c;border:1px solid #262632;padding:28px 24px;border-radius:18px;width:min(330px,90vw);text-align:center;box-shadow:0 18px 50px #000a}.logo{width:48px;height:48px;margin:0 auto 12px}h1{font-size:19px;margin:0 0 6px;letter-spacing:-.01em}p.sub{margin:0 0 18px;font-size:13px;color:#ffffff8a}input{width:100%;box-sizing:border-box;padding:12px;border-radius:11px;border:1px solid #30303e;background:#0a0a0e;color:#fff;font:inherit;text-align:center;letter-spacing:7px;font-size:18px}input:focus{outline:2px solid #ff3b5c;border-color:transparent}button{margin-top:12px;width:100%;padding:12px;border:0;border-radius:11px;background:#ff3b5c;color:#fff;font:inherit;font-weight:600;cursor:pointer;transition:filter .15s}button:hover{filter:brightness(1.08)}</style></head><body><form class="box" method="POST" action="/login"><img class="logo" src="/icon.svg" alt=""><h1>Video Browser</h1><p class="sub">Enter PIN to continue</p><input name="pin" type="password" inputmode="numeric" placeholder="••••" autofocus autocomplete="current-password"><button type="submit">Unlock</button>`+errHTML+`</form></body></html>`)
}

func (s *Server) handleStatic(name, contentType string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, err := webFS.ReadFile(name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "public, max-age=86400")
		_, _ = w.Write(b)
	}
}

func (s *Server) handlePage(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, err := webFS.ReadFile(name)
		if err != nil {
			http.Error(w, "page missing", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(b)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func readJSON(r *http.Request, dst any) error {
	defer r.Body.Close()
	lim := io.LimitReader(r.Body, 1<<20)
	return json.NewDecoder(lim).Decode(dst)
}

func (s *Server) diskSpace() (total, free uint64) {
	if runtime.GOOS != "linux" {
		return 0, 0
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(s.store.root, &st); err != nil {
		return 0, 0
	}
	return st.Blocks * uint64(st.Bsize), st.Bavail * uint64(st.Bsize)
}

func (s *Server) canWrite() bool {
	if !s.store.IsMounted() {
		return false
	}
	testPath := filepath.Join(s.store.dataDir, ".wtest")
	if err := os.MkdirAll(s.store.dataDir, 0o755); err != nil {
		return false
	}
	f, err := os.OpenFile(testPath, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return false
	}
	f.Close()
	_ = os.Remove(testPath)
	return true
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	mounted := s.store.IsMounted()
	scanning, found, scanErr := s.fs.ScanState()
	diskTotal, diskFree := uint64(0), uint64(0)
	if mounted {
		diskTotal, diskFree = s.diskSpace()
	}

	s.store.mu.RLock()
	label := s.store.db.RootLabel
	last := s.store.db.Last
	dd := s.store.db.Dedupe
	st := s.store.StatsLocked()
	dirSet := make(map[string]int)
	for _, it := range s.store.db.Items {
		if it.Gone {
			continue
		}
		d := filepath.ToSlash(filepath.Dir(filepath.FromSlash(it.Rel)))
		if d == "." {
			d = "/"
		}
		dirSet[d]++
	}
	s.store.mu.RUnlock()

	type dirEntry struct {
		Path  string `json:"path"`
		Count int    `json:"count"`
	}
	dirs := make([]dirEntry, 0, len(dirSet))
	for p, c := range dirSet {
		dirs = append(dirs, dirEntry{Path: p, Count: c})
	}
	sort.Slice(dirs, func(i, j int) bool { return naturalLess(dirs[i].Path, dirs[j].Path) })

	writeJSON(w, http.StatusOK, map[string]any{
		"version":      Version,
		"label":        label,
		"root":         s.store.root,
		"dataDir":      s.store.dataDir,
		"indexPath":    s.store.idxPath,
		"keepDir":      s.fs.KeepDir(),
		"rmDir":        s.fs.RemovableDir(),
		"mode":         map[bool]string{true: "copy", false: "move"}[s.cfg.CopyKeep],
		"flat":         !s.cfg.PreserveDirs,
		"preserveDirs": s.cfg.PreserveDirs,
		"mounted":      mounted,
		"canWrite":  s.canWrite(),
		"scanning":  scanning,
		"found":     found,
		"scanError": scanErr,
		"last":      last,
		"diskTotal": diskTotal,
		"diskFree":  diskFree,
		"pinOn":     s.cfg.PIN != "",
		"fullHash":  s.cfg.FullHash,
		"dedupe":    dd,
		"job":       s.dedupe.Status(),
		"stats":     st,
		"dirs":      dirs,
	})
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	s.store.mu.RLock()
	st := s.store.StatsLocked()
	dd := s.store.db.Dedupe
	bmCount := len(s.store.db.Bookmarks)
	s.store.mu.RUnlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"stats":     st,
		"bookmarks": bmCount,
		"dedupe":    dd,
	})
}

func (s *Server) handleItems(w http.ResponseWriter, r *http.Request) {
	dirFilter := strings.TrimSpace(r.URL.Query().Get("dir"))
	views := s.store.ListViews()
	if dirFilter != "" {
		if dirFilter == "/" {
			dirFilter = ""
		}
		filtered := make([]ItemView, 0, len(views))
		for _, v := range views {
			if dirFilter == "" {
				if v.Dir == "" {
					filtered = append(filtered, v)
				}
			} else if v.Dir == dirFilter || strings.HasPrefix(v.Dir, dirFilter+"/") {
				filtered = append(filtered, v)
			}
		}
		views = filtered
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": views})
}

func (s *Server) handleRescan(w http.ResponseWriter, r *http.Request) {
	go func() { _ = s.fs.Scan(true) }()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleSeen(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		OK  *bool    `json:"ok"`
		Pos *float64 `json:"pos"`
	}
	_ = readJSON(r, &body)

	s.store.mu.Lock()
	it := s.store.db.Items[id]
	if it == nil {
		s.store.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	now := time.Now().UnixMilli()
	if it.Seen == 0 {
		it.Seen = now
	}
	if now-it.LastSeen > 15000 {
		it.WatchCount++
	}
	it.LastSeen = now
	if body.OK != nil {
		it.NP = !*body.OK
	}
	if body.Pos != nil && *body.Pos >= 0 {
		it.Pos = *body.Pos
	}
	s.store.db.Last = it.ID
	st := s.store.StatsLocked()
	s.store.mu.Unlock()

	s.store.ScheduleSave()
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleProgress(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Pos float64 `json:"pos"`
	}
	if err := readJSON(r, &body); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	s.store.mu.Lock()
	it := s.store.db.Items[id]
	if it == nil {
		s.store.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	if body.Pos >= 0 {
		it.Pos = body.Pos
	}
	s.store.mu.Unlock()
	s.store.ScheduleSave()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleMove(w http.ResponseWriter, r *http.Request) {
	var body struct {
		IDs []string `json:"ids"`
		To  string   `json:"to"`
	}
	if err := readJSON(r, &body); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	switch body.To {
	case "kept", "removable", "back", "seen":
	default:
		http.Error(w, "invalid target", http.StatusBadRequest)
		return
	}
	results := s.fs.MoveItems(body.IDs, body.To)
	writeJSON(w, http.StatusOK, map[string]any{
		"results": results,
		"stats":   s.store.Stats(),
	})
}

func (s *Server) handleCompare(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	s.store.mu.RLock()
	it := s.store.db.Items[id]
	if it == nil {
		s.store.mu.RUnlock()
		http.NotFound(w, r)
		return
	}
	kid := it.DOf
	if kid == "" {
		kid = it.ID
	}
	mem := make([]*Item, 0, 12)
	if k := s.store.db.Items[kid]; k != nil {
		mem = append(mem, k)
	}
	for _, x := range s.store.db.Items {
		if x.DOf == kid && x.ID != kid && !x.Gone {
			mem = append(mem, x)
			if len(mem) >= 12 {
				break
			}
		}
	}
	kind := it.DK
	if kind == "" {
		for _, m := range mem {
			if m.DK != "" {
				kind = m.DK
				break
			}
		}
	}
	type cmpFile struct {
		ID      string  `json:"id"`
		Role    string  `json:"role"`
		Self    bool    `json:"self"`
		Name    string  `json:"name"`
		Path    string  `json:"path"`
		Rel     string  `json:"rel"`
		State   string  `json:"state,omitempty"`
		Match   string  `json:"match,omitempty"`
		Size    int64   `json:"size"`
		Mtime   int64   `json:"mtime"`
		Missing bool    `json:"missing"`
		W       int     `json:"w,omitempty"`
		H       int     `json:"h,omitempty"`
		Dur     float64 `json:"dur,omitempty"`
		Codec   string  `json:"codec,omitempty"`
		Sha     string  `json:"sha,omitempty"`
	}
	files := make([]cmpFile, 0, len(mem))
	for _, m := range mem {
		p := s.fs.CurrentPath(m)
		st, err := os.Stat(p)
		sz, mt := m.Size, m.Mtime
		if err == nil {
			sz = st.Size()
			mt = st.ModTime().UnixMilli()
		}
		role := "copy"
		match := m.DK
		if m.ID == kid {
			role = "original"
			match = ""
		}
		dur := m.Dur
		if dur < 0 {
			dur = 0
		}
		sha := m.Sha
		if len(sha) > 12 {
			sha = sha[:12]
		}
		files = append(files, cmpFile{
			ID:      m.ID,
			Role:    role,
			Self:    m.ID == it.ID,
			Name:    filepath.Base(filepath.FromSlash(m.Rel)),
			Path:    p,
			Rel:     m.Rel,
			State:   m.Dest,
			Match:   match,
			Size:    sz,
			Mtime:   mt,
			Missing: err != nil,
			W:       m.W,
			H:       m.H,
			Dur:     dur,
			Codec:   m.Codec,
			Sha:     sha,
		})
	}
	s.store.mu.RUnlock()
	writeJSON(w, http.StatusOK, map[string]any{"kind": kind, "files": files})
}

func (s *Server) handleDedupeStart(w http.ResponseWriter, r *http.Request) {
	var body struct {
		FullHash *bool `json:"fullHash"`
	}
	_ = readJSON(r, &body)
	fh := s.cfg.FullHash
	if body.FullHash != nil {
		fh = *body.FullHash
	}
	if err := s.dedupe.Start(fh, false); err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleDedupeStop(w http.ResponseWriter, r *http.Request) {
	s.dedupe.Stop()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleListBookmarks(w http.ResponseWriter, r *http.Request) {
	itemID := r.URL.Query().Get("item")
	withItems := r.URL.Query().Get("withItems") == "1"
	s.store.mu.RLock()
	if !withItems {
		out := make([]*Bookmark, 0, len(s.store.db.Bookmarks))
		for _, b := range s.store.db.Bookmarks {
			if itemID == "" || b.ItemID == itemID {
				out = append(out, b)
			}
		}
		s.store.mu.RUnlock()
		sort.Slice(out, func(i, j int) bool { return out[i].At > out[j].At })
		writeJSON(w, http.StatusOK, map[string]any{"bookmarks": out})
		return
	}
	type bmRow struct {
		ID       string  `json:"id"`
		ItemID   string  `json:"itemId"`
		T        float64 `json:"t"`
		Note     string  `json:"note,omitempty"`
		At       int64   `json:"at"`
		Name     string  `json:"name"`
		Rel      string  `json:"rel"`
		Kind     string  `json:"kind"`
		Dur      float64 `json:"dur,omitempty"`
		HasThumb bool    `json:"hasThumb,omitempty"`
	}
	out := make([]bmRow, 0, len(s.store.db.Bookmarks))
	for _, b := range s.store.db.Bookmarks {
		if itemID != "" && b.ItemID != itemID {
			continue
		}
		it := s.store.db.Items[b.ItemID]
		if it == nil || it.Gone {
			continue
		}
		dur := it.Dur
		if dur < 0 {
			dur = 0
		}
		out = append(out, bmRow{
			ID:       b.ID,
			ItemID:   b.ItemID,
			T:        b.T,
			Note:     b.Note,
			At:       b.At,
			Name:     filepath.Base(filepath.FromSlash(it.Rel)),
			Rel:      it.Rel,
			Kind:     it.Kind,
			Dur:      dur,
			HasThumb: s.store.hasThumb(it.ID),
		})
	}
	s.store.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].At > out[j].At })
	writeJSON(w, http.StatusOK, map[string]any{"bookmarks": out})
}

func (s *Server) handleAddBookmark(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ItemID string  `json:"itemId"`
		T      float64 `json:"t"`
		Note   string  `json:"note"`
	}
	if err := readJSON(r, &body); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if body.T < 0 {
		body.T = 0
	}
	body.Note = strings.TrimSpace(body.Note)
	if len(body.Note) > 200 {
		body.Note = body.Note[:200]
	}

	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	bmID := "bm-" + hex.EncodeToString(rnd[:])

	s.store.mu.Lock()
	it := s.store.db.Items[body.ItemID]
	if it == nil {
		s.store.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	bm := &Bookmark{
		ID:     bmID,
		ItemID: body.ItemID,
		T:      body.T,
		Note:   body.Note,
		At:     time.Now().UnixMilli(),
	}
	s.store.db.Bookmarks[bmID] = bm
	st := s.store.StatsLocked()
	s.store.mu.Unlock()

	s.store.ScheduleSave()
	writeJSON(w, http.StatusOK, map[string]any{"bookmark": bm, "stats": st})
}

func (s *Server) handleDelBookmark(w http.ResponseWriter, r *http.Request) {
	bmID := r.PathValue("id")
	s.store.mu.Lock()
	delete(s.store.db.Bookmarks, bmID)
	st := s.store.StatsLocked()
	s.store.mu.Unlock()
	s.store.ScheduleSave()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "stats": st})
}

func (s *Server) handleFile(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.store.mu.RLock()
	it := s.store.db.Items[id]
	s.store.mu.RUnlock()
	if it == nil {
		http.NotFound(w, r)
		return
	}
	p := s.fs.CurrentPath(it)
	if !inside(p, s.store.root) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	f, err := os.Open(p)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		http.NotFound(w, r)
		return
	}
	if ct := mime.TypeByExtension(strings.ToLower(filepath.Ext(p))); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("Cache-Control", "private, max-age=3600")
	http.ServeContent(w, r, filepath.Base(p), st.ModTime(), f)
}

func (s *Server) handleGetThumb(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !safeID(id) {
		http.NotFound(w, r)
		return
	}
	s.store.mu.RLock()
	it := s.store.db.Items[id]
	s.store.mu.RUnlock()
	if it == nil {
		http.NotFound(w, r)
		return
	}
	tp := s.store.ThumbPath(id)
	if f, err := os.Open(tp); err == nil {
		defer f.Close()
		if st, serr := f.Stat(); serr == nil && st.Size() > 0 {
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Cache-Control", "private, max-age=604800")
			http.ServeContent(w, r, id+".jpg", st.ModTime(), f)
			return
		}
	}
	http.NotFound(w, r)
}

func (s *Server) handlePutThumb(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !safeID(id) {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	if !s.store.IsMounted() {
		http.Error(w, "storage not mounted", http.StatusServiceUnavailable)
		return
	}
	s.store.mu.RLock()
	it := s.store.db.Items[id]
	s.store.mu.RUnlock()
	if it == nil {
		http.NotFound(w, r)
		return
	}
	defer r.Body.Close()
	data, err := io.ReadAll(io.LimitReader(r.Body, maxThumbBytes+1))
	if err != nil || len(data) == 0 || len(data) > maxThumbBytes {
		http.Error(w, "invalid thumbnail size", http.StatusBadRequest)
		return
	}
	// Validate JPEG magic bytes (FF D8 FF).
	if len(data) < 3 || data[0] != 0xFF || data[1] != 0xD8 || data[2] != 0xFF {
		http.Error(w, "thumbnail must be JPEG", http.StatusBadRequest)
		return
	}
	if err := os.MkdirAll(s.store.ThumbsDir(), 0o755); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	matchOwner(s.store.dataDir, s.store.ThumbsDir())
	dst := s.store.ThumbPath(id)
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	matchOwner(s.store.dataDir, dst)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleReport(w http.ResponseWriter, r *http.Request) {
	s.store.mu.RLock()
	label := s.store.db.RootLabel
	st := s.store.StatsLocked()
	items := s.store.ListItemsLocked()
	groups := append([]DupGroup(nil), s.store.db.Groups...)
	dd := s.store.db.Dedupe
	var bms []*Bookmark
	for _, b := range s.store.db.Bookmarks {
		bms = append(bms, b)
	}
	sort.Slice(bms, func(i, j int) bool { return bms[i].At < bms[j].At })
	s.store.mu.RUnlock()

	var un, np, kept, rm []*Item
	for _, it := range items {
		if it.Seen == 0 {
			un = append(un, it)
		}
		if it.NP {
			np = append(np, it)
		}
		if it.Dest == "kept" {
			kept = append(kept, it)
		}
		if it.Dest == "removable" {
			rm = append(rm, it)
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "# Review report: %s\n\n", label)
	fmt.Fprintf(&b, "Root: `%s`  \nGenerated: %s  \nKept (flat): `%s`  \nRemovable (flat): `%s`\n\n",
		s.store.root, time.Now().UTC().Format(time.RFC3339), s.fs.KeepDir(), s.fs.RemovableDir())
	fmt.Fprintf(&b, "| Total | Reviewed | Unseen | Kept | Removable | Bookmarked | Not previewable |\n|---|---|---|---|---|---|---|\n")
	fmt.Fprintf(&b, "| %d | %d | %d | %d | %d | %d | %d |\n\n",
		st.Total, st.Seen, st.Total-st.Seen, st.Kept, st.Rm, st.Bookmarked, st.NP)
	if len(un) > 0 {
		fmt.Fprintf(&b, "**%d files are not reviewed yet.**\n\n", len(un))
	} else {
		b.WriteString("**Every file was reviewed.**\n\n")
	}

	writeList := func(title string, list []*Item, fn func(*Item) string) {
		fmt.Fprintf(&b, "## %s (%d)\n", title, len(list))
		if len(list) == 0 {
			b.WriteString("_none_\n\n")
			return
		}
		for _, it := range list {
			b.WriteString(fn(it) + "\n")
		}
		b.WriteString("\n")
	}
	writeList("Not reviewed", un, func(i *Item) string { return fmt.Sprintf("- `%s`", i.Rel) })
	writeList("Not previewable in browser", np, func(i *Item) string { return fmt.Sprintf("- `%s`", i.Rel) })
	writeList("Kept (flat)", kept, func(i *Item) string { return fmt.Sprintf("- `%s` -> `%s/%s`", i.Rel, s.cfg.KeepName, i.MovedName) })
	writeList("Removable (flat)", rm, func(i *Item) string { return fmt.Sprintf("- `%s` -> `%s/%s`", i.Rel, s.cfg.RemovableName, i.MovedName) })

	fmt.Fprintf(&b, "## Bookmarks (%d)\n", len(bms))
	if len(bms) == 0 {
		b.WriteString("_none_\n\n")
	} else {
		s.store.mu.RLock()
		for _, bm := range bms {
			rel := bm.ItemID
			if it := s.store.db.Items[bm.ItemID]; it != nil {
				rel = it.Rel
			}
			fmt.Fprintf(&b, "- `%s` @ %.1fs — %s\n", rel, bm.T, bm.Note)
		}
		s.store.mu.RUnlock()
		b.WriteString("\n")
	}

	if dd != nil {
		fmt.Fprintf(&b, "## Duplicate groups (scan %s)\n", time.UnixMilli(dd.At).UTC().Format(time.RFC3339))
	} else {
		b.WriteString("## Duplicate groups (not scanned)\n")
	}
	if len(groups) == 0 {
		b.WriteString("_none_\n")
	} else {
		s.store.mu.RLock()
		for _, g := range groups {
			fmt.Fprintf(&b, "### %s: %s\n", g.Kind, g.Note)
			for _, id := range g.IDs {
				m := s.store.db.Items[id]
				if m == nil {
					continue
				}
				tag := "        "
				if id == g.Keep {
					tag = "**keep**"
				}
				stLabel := ""
				if m.Dest != "" {
					stLabel = " [" + m.Dest + "]"
				}
				fmt.Fprintf(&b, "- %s `%s` (%.1f MB)%s\n", tag, m.Rel, float64(m.Size)/1048576.0, stLabel)
			}
			b.WriteString("\n")
		}
		s.store.mu.RUnlock()
	}

	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="review-report.md"`)
	_, _ = io.WriteString(w, b.String())
}

func structToMap(v any) map[string]any {
	b, _ := json.Marshal(v)
	m := make(map[string]any)
	_ = json.Unmarshal(b, &m)
	return m
}
