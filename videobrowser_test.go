package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNormalizeName(t *testing.T) {
	cases := map[string]string{
		"Vacation.2025.1080p.x264.mp4":       "vacation 2025",
		"vacation_2025 (1).mkv":              "vacation 2025",
		"My_Clip-copy.mp4":                   "my clip",
		"Episode.01.720p.WEB-DL.HEVC.10bit.mkv": "episode 01",
	}
	for in, want := range cases {
		if got := normalizeName(in); got != want {
			t.Errorf("normalizeName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFlatMoveCollisionAndUndo(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, ".videobrowser")
	subA := filepath.Join(root, "a", "nested")
	subB := filepath.Join(root, "b", "other")
	if err := os.MkdirAll(subA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(subB, 0o755); err != nil {
		t.Fatal(err)
	}
	pA := filepath.Join(subA, "clip.mp4")
	pB := filepath.Join(subB, "clip.mp4")
	_ = os.WriteFile(pA, []byte("aaaa-content"), 0o644)
	_ = os.WriteFile(pB, []byte("bbbb-content-diff"), 0o644)

	st := NewStore(root, dataDir, false)
	fm := NewFSManager(st, Config{Root: root, DataDir: dataDir, KeepName: "kept", RemovableName: "removable"})
	if err := fm.Scan(false); err != nil {
		t.Fatal(err)
	}
	idA := itemIDFromRel("a/nested/clip.mp4")
	idB := itemIDFromRel("b/other/clip.mp4")

	res := fm.MoveItems([]string{idA, idB}, "kept")
	if len(res) != 2 {
		t.Fatalf("expected 2 results, got %d", len(res))
	}
	// Verify FLAT layout (no subdirectories inside kept/)
	ents, err := os.ReadDir(filepath.Join(root, "kept"))
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 2 {
		t.Fatalf("expected 2 flat files in kept/, got %d", len(ents))
	}
	for _, e := range ents {
		if e.IsDir() {
			t.Fatalf("unexpected subdirectory in kept/: %s", e.Name())
		}
	}
	if _, err := os.Stat(filepath.Join(root, "kept", "clip.mp4")); err != nil {
		t.Fatalf("expected kept/clip.mp4: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "kept", "clip_1.mp4")); err != nil {
		t.Fatalf("expected kept/clip_1.mp4: %v", err)
	}

	// Verify portability: reload index from a different root path simulation
	st2 := NewStore(root, dataDir, false)
	if err := st2.Load(); err != nil {
		t.Fatal(err)
	}
	if st2.db.Items[idA].MovedName != "clip.mp4" || st2.db.Items[idB].MovedName != "clip_1.mp4" {
		t.Fatalf("unexpected movedNames: %+v %+v", st2.db.Items[idA], st2.db.Items[idB])
	}

	// Undo both -> must return to exact original subdirectories
	fm2 := NewFSManager(st2, Config{Root: root, DataDir: dataDir, KeepName: "kept", RemovableName: "removable"})
	fm2.MoveItems([]string{idA, idB}, "back")
	if b, err := os.ReadFile(pA); err != nil || string(b) != "aaaa-content" {
		t.Fatalf("restore A failed: %q %v", b, err)
	}
	if b, err := os.ReadFile(pB); err != nil || string(b) != "bbbb-content-diff" {
		t.Fatalf("restore B failed: %q %v", b, err)
	}
}

func TestDedupeIdenticalAndSimilarName(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, ".videobrowser")
	_ = os.MkdirAll(filepath.Join(root, "d1"), 0o755)
	_ = os.MkdirAll(filepath.Join(root, "d2"), 0o755)
	payload := bytes.Repeat([]byte("0123456789abcdef"), 2048)
	_ = os.WriteFile(filepath.Join(root, "d1", "movie.mp4"), payload, 0o644)
	_ = os.WriteFile(filepath.Join(root, "d2", "movie_copy.mp4"), payload, 0o644)

	st := NewStore(root, dataDir, false)
	fm := NewFSManager(st, Config{Root: root, DataDir: dataDir})
	if err := fm.Scan(false); err != nil {
		t.Fatal(err)
	}
	dd := NewDeduper(st, fm)
	if err := dd.Run(true, false); err != nil {
		t.Fatal(err)
	}
	if st.db.Dedupe == nil || st.db.Dedupe.Identical != 1 {
		t.Fatalf("expected 1 identical group, got %+v", st.db.Dedupe)
	}
	if st.db.Dedupe.Reclaim != int64(len(payload)) {
		t.Fatalf("expected reclaim=%d, got %d", len(payload), st.db.Dedupe.Reclaim)
	}
}

func TestMountGuardPreventsWriteWhenUnmounted(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, ".videobrowser")
	st := NewStore(root, dataDir, false)
	st.mountChk = func(string) (bool, error) { return false, nil }
	if err := st.Flush(); err == nil {
		t.Fatal("expected Flush to fail when unmounted")
	}
	if _, err := os.Stat(st.idxPath); err == nil {
		t.Fatal("index.json should not be created when unmounted")
	}
}

func TestPINRangeBookmarksAndThumbUpload(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, ".videobrowser")
	fileBytes := bytes.Repeat([]byte("Z"), 4096)
	_ = os.WriteFile(filepath.Join(root, "sample.mp4"), fileBytes, 0o644)

	cfg := Config{Root: root, DataDir: dataDir, PIN: "1234", KeepName: "kept", RemovableName: "removable"}
	st := NewStore(root, dataDir, false)
	fm := NewFSManager(st, cfg)
	if err := fm.Scan(false); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(cfg, st, fm, NewDeduper(st, fm))
	h := srv.Handler()
	id := itemIDFromRel("sample.mp4")

	// Unauthenticated API -> 401
	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without PIN, got %d", rec.Code)
	}

	// Range request with PIN cookie -> 206 Partial Content
	pinCk := &http.Cookie{Name: pinCookieName, Value: "1234"}
	req = httptest.NewRequest(http.MethodGet, "/file/"+id, nil)
	req.AddCookie(pinCk)
	req.Header.Set("Range", "bytes=0-1023")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent || rec.Body.Len() != 1024 {
		t.Fatalf("expected 206 with 1024 bytes, got %d (%d bytes)", rec.Code, rec.Body.Len())
	}

	// Bookmark CRUD
	req = httptest.NewRequest(http.MethodPost, "/api/bookmarks", strings.NewReader(`{"itemId":"`+id+`","t":12.5,"note":"cool part"}`))
	req.AddCookie(pinCk)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("add bookmark failed: %d %s", rec.Code, rec.Body.String())
	}
	var bmResp struct {
		Bookmark Bookmark `json:"bookmark"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &bmResp)
	if bmResp.Bookmark.ID == "" || bmResp.Bookmark.T != 12.5 {
		t.Fatalf("unexpected bookmark: %+v", bmResp.Bookmark)
	}

	// Reject non-JPEG thumbnail upload
	req = httptest.NewRequest(http.MethodPost, "/api/thumb/"+id, strings.NewReader("not-a-jpeg"))
	req.AddCookie(pinCk)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-JPEG thumb, got %d", rec.Code)
	}

	// Accept valid JPEG magic bytes
	fakeJPG := append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, bytes.Repeat([]byte{0}, 64)...)
	req = httptest.NewRequest(http.MethodPost, "/api/thumb/"+id, bytes.NewReader(fakeJPG))
	req.AddCookie(pinCk)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for JPEG thumb, got %d", rec.Code)
	}
	// GET thumb now serves it
	req = httptest.NewRequest(http.MethodGet, "/thumb/"+id, nil)
	req.AddCookie(pinCk)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("expected 200 image/jpeg, got %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
}

func TestPreserveDirsMoveAndUndo(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, ".videobrowser")
	sub := filepath.Join(root, "shows", "s1")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	orig := filepath.Join(sub, "ep1.mp4")
	_ = os.WriteFile(orig, []byte("episode-data"), 0o644)

	st := NewStore(root, dataDir, false)
	fm := NewFSManager(st, Config{Root: root, DataDir: dataDir, PreserveDirs: true})
	if err := fm.Scan(false); err != nil {
		t.Fatal(err)
	}
	id := itemIDFromRel("shows/s1/ep1.mp4")
	fm.MoveItems([]string{id}, "kept")
	keptPath := filepath.Join(root, "kept", "shows", "s1", "ep1.mp4")
	if _, err := os.Stat(keptPath); err != nil {
		t.Fatalf("expected preserved path %s: %v", keptPath, err)
	}
	fm.MoveItems([]string{id}, "back")
	if _, err := os.Stat(orig); err != nil {
		t.Fatalf("expected restored original %s: %v", orig, err)
	}
	if _, err := os.Stat(filepath.Join(root, "kept", "shows")); !os.IsNotExist(err) {
		t.Fatalf("expected empty kept/shows subdir to be removed on undo")
	}
}
