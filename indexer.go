package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math/bits"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"time"
)

func runIndexCmd(args []string) error {
	fs := flag.NewFlagSet("index", flag.ContinueOnError)
	root := fs.String("root", ".", "path to mounted archive root")
	dataDir := fs.String("data-dir", "", "index/thumbs directory (default: <root>/.videobrowser)")
	genThumbs := fs.Bool("thumbs", false, "generate 320px JPEG thumbnails using ffmpeg")
	thumbJobs := fs.Int("thumb-jobs", 4, "parallel thumbnail jobs")
	doDedupe := fs.Bool("dedupe", false, "run duplicate detection and persist groups")
	visual := fs.Bool("visual-dedupe", false, "compute 5-frame dHash fingerprints using ffmpeg (implies --dedupe)")
	fullHash := fs.Bool("full-hash", true, "verify size+sampled matches with full SHA-256")
	keepName := fs.String("keep-name", defaultKeep, "kept folder name at root")
	rmName := fs.String("removable-name", defaultRm, "removable folder name at root")
	if err := fs.Parse(args); err != nil {
		return err
	}

	absRoot, err := filepath.Abs(*root)
	if err != nil {
		return err
	}
	dd := *dataDir
	if dd == "" {
		dd = filepath.Join(absRoot, ".videobrowser")
	} else {
		dd, err = filepath.Abs(dd)
		if err != nil {
			return err
		}
	}

	ffmpegPath, _ := exec.LookPath("ffmpeg")
	ffprobePath, _ := exec.LookPath("ffprobe")
	fmt.Printf("Indexing %s\n  data dir: %s\n  ffmpeg: %s\n  ffprobe: %s\n",
		absRoot, dd, pathOrMissing(ffmpegPath), pathOrMissing(ffprobePath))

	store := NewStore(absRoot, dd, false)
	if err := store.Load(); err != nil {
		return fmt.Errorf("load index: %w", err)
	}
	fsm := NewFSManager(store, Config{
		Root:          absRoot,
		DataDir:       dd,
		KeepName:      *keepName,
		RemovableName: *rmName,
	})
	fsm.RecoverInterrupted()

	fmt.Println("Scanning media files...")
	// Use pure-Go probe during scan only when ffprobe isn't installed.
	if err := fsm.Scan(ffprobePath == ""); err != nil {
		return fmt.Errorf("scan: %w", err)
	}

	store.mu.RLock()
	items := store.ListItemsLocked()
	store.mu.RUnlock()
	fmt.Printf("Found %d media files.\n", len(items))

	if ffprobePath != "" {
		var need []*Item
		store.mu.RLock()
		for _, it := range items {
			if it.Kind == "video" && it.Dur == 0 {
				need = append(need, it)
			}
		}
		store.mu.RUnlock()
		if len(need) > 0 {
			fmt.Printf("Probing %d videos with ffprobe...\n", len(need))
			var done atomic.Int64
			_ = runPool(len(need), *thumbJobs, nil, func(i int) {
				it := need[i]
				meta := ffprobeMeta(ffprobePath, fsm.CurrentPath(it))
				store.mu.Lock()
				it.Dur = meta.Dur
				it.W = meta.W
				it.H = meta.H
				it.Codec = meta.Codec
				store.mu.Unlock()
				n := done.Add(1)
				if n%25 == 0 || int(n) == len(need) {
					fmt.Printf("  probed %d / %d\n", n, len(need))
				}
			})
			_ = store.Flush()
		}
	}

	if *genThumbs {
		if ffmpegPath == "" {
			fmt.Fprintln(os.Stderr, "warning: ffmpeg not found; skipping thumbnail generation")
		} else {
			if err := os.MkdirAll(store.ThumbsDir(), 0o755); err != nil {
				return err
			}
			var need []*Item
			for _, it := range items {
				if it.Kind == "video" && !store.hasThumb(it.ID) {
					need = append(need, it)
				}
			}
			fmt.Printf("Generating %d missing video thumbnails...\n", len(need))
			var done, okCnt, failCnt atomic.Int64
			_ = runPool(len(need), *thumbJobs, nil, func(i int) {
				it := need[i]
				out := store.ThumbPath(it.ID)
				if makeThumb(ffmpegPath, fsm.CurrentPath(it), it.Kind, out) {
					okCnt.Add(1)
				} else {
					failCnt.Add(1)
				}
				n := done.Add(1)
				if n%25 == 0 || int(n) == len(need) {
					fmt.Printf("  thumbs %d / %d (ok=%d fail=%d)\n", n, len(need), okCnt.Load(), failCnt.Load())
				}
			})
		}
	}

	if *visual && ffmpegPath != "" {
		var need []*Item
		store.mu.RLock()
		for _, it := range items {
			if it.Kind == "video" && it.Dur > 0 && len(it.VF) == 0 && it.Dest != "removable" {
				need = append(need, it)
			}
		}
		store.mu.RUnlock()
		if len(need) > 0 {
			fmt.Printf("Computing frame hashes for %d videos (duration clusters)...\n", len(need))
			// Only hash videos whose duration is within 1s of another video (huge speedup).
			clusters := findDurationNeighbors(need)
			fmt.Printf("  %d videos share a duration window and need frame hashes\n", len(clusters))
			var done atomic.Int64
			_ = runPool(len(clusters), maxInt(1, *thumbJobs/2), nil, func(i int) {
				it := clusters[i]
				hashes := make([]string, 0, 5)
				for _, frac := range []float64{0.1, 0.3, 0.5, 0.7, 0.9} {
					hashes = append(hashes, frameDHash(ffmpegPath, fsm.CurrentPath(it), it.Dur*frac))
				}
				store.mu.Lock()
				it.VF = hashes
				store.mu.Unlock()
				n := done.Add(1)
				if n%10 == 0 || int(n) == len(clusters) {
					fmt.Printf("  frames %d / %d\n", n, len(clusters))
				}
			})
			_ = store.Flush()
		}
		*doDedupe = true
	} else if *visual {
		fmt.Fprintln(os.Stderr, "warning: ffmpeg not found; falling back to physical-parameter deduplication")
		*doDedupe = true
	}

	if *doDedupe {
		fmt.Println("Running duplicate detection...")
		ddp := NewDeduper(store, fsm)
		if err := ddp.Run(*fullHash, *visual && ffmpegPath != ""); err != nil {
			return err
		}
		store.mu.RLock()
		sum := store.db.Dedupe
		store.mu.RUnlock()
		if sum != nil {
			fmt.Printf("Dedupe done: identical=%d same-video=%d same-params=%d similar-name=%d reclaim=%d bytes\n",
				sum.Identical, sum.SameVideo, sum.SameParams, sum.SimilarName, sum.Reclaim)
		}
	}

	if err := store.Flush(); err != nil {
		return err
	}
	st := store.Stats()
	fmt.Printf("Done. total=%d seen=%d kept=%d removable=%d bookmarks=%d thumbs=%d\n",
		st.Total, st.Seen, st.Kept, st.Rm, st.Bookmarked, st.Thumbs)
	return nil
}

func pathOrMissing(p string) string {
	if p == "" {
		return "not found"
	}
	return p
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func findDurationNeighbors(vids []*Item) []*Item {
	// Mark any video within 1.0s of another video.
	keep := make(map[string]bool)
	for i := 0; i < len(vids); i++ {
		for j := i + 1; j < len(vids); j++ {
			d := vids[i].Dur - vids[j].Dur
			if d < 0 {
				d = -d
			}
			if d <= 1.0 {
				keep[vids[i].ID] = true
				keep[vids[j].ID] = true
			}
		}
	}
	var out []*Item
	for _, it := range vids {
		if keep[it.ID] {
			out = append(out, it)
		}
	}
	return out
}

func ffprobeMeta(ffprobePath, file string) MediaMeta {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffprobePath,
		"-v", "error",
		"-select_streams", "v:0",
		"-show_entries", "stream=width,height,codec_name:format=duration",
		"-of", "json",
		file,
	)
	out, err := cmd.Output()
	if err != nil {
		if m, ok := probeFile(file); ok {
			return m
		}
		return MediaMeta{Dur: -1}
	}
	var parsed struct {
		Streams []struct {
			Width     int    `json:"width"`
			Height    int    `json:"height"`
			CodecName string `json:"codec_name"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return MediaMeta{Dur: -1}
	}
	m := MediaMeta{Dur: -1}
	if d, derr := strconv.ParseFloat(parsed.Format.Duration, 64); derr == nil && d > 0 {
		m.Dur = d
	}
	if len(parsed.Streams) > 0 {
		m.W = parsed.Streams[0].Width
		m.H = parsed.Streams[0].Height
		m.Codec = parsed.Streams[0].CodecName
	}
	return m
}

func makeThumb(ffmpegPath, file, kind, outPath string) bool {
	attempts := [][]string{
		{"-v", "error", "-ss", "1", "-i", file, "-frames:v", "1", "-vf", "scale=320:-2", "-q:v", "5", "-y", outPath},
		{"-v", "error", "-i", file, "-frames:v", "1", "-vf", "scale=320:-2", "-q:v", "5", "-y", outPath},
	}
	if kind != "video" {
		attempts = attempts[1:]
	}
	tmp := outPath + ".tmp.jpg"
	for _, a := range attempts {
		a[len(a)-1] = tmp
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		cmd := exec.CommandContext(ctx, ffmpegPath, a...)
		err := cmd.Run()
		cancel()
		if err == nil {
			if st, serr := os.Stat(tmp); serr == nil && st.Size() > 0 {
				if rerr := os.Rename(tmp, outPath); rerr == nil {
					return true
				}
			}
		}
		_ = os.Remove(tmp)
	}
	return false
}

func frameDHash(ffmpegPath, file string, t float64) string {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffmpegPath,
		"-v", "error",
		"-ss", fmt.Sprintf("%.2f", t),
		"-i", file,
		"-frames:v", "1",
		"-vf", "scale=9:8:flags=area,format=gray",
		"-f", "rawvideo",
		"-",
	)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	if err := cmd.Run(); err != nil || buf.Len() < 72 {
		return ""
	}
	raw := buf.Bytes()
	var val uint64
	for r := 0; r < 8; r++ {
		for c := 0; c < 8; c++ {
			val <<= 1
			if raw[r*9+c] > raw[r*9+c+1] {
				val |= 1
			}
		}
	}
	pop := bits.OnesCount64(val)
	if pop < 10 || pop > 54 {
		return ""
	}
	return strconv.FormatUint(val, 16)
}
