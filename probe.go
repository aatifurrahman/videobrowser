package main

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

type MediaMeta struct {
	Dur   float64
	W     int
	H     int
	Codec string
}

var (
	reCopySuffix = regexp.MustCompile(`(?i)[\s._-]+(copy|dup|duplicate|final|\(\d+\)|\[\d+\]|\d{1,2})$`)
	reResToken   = regexp.MustCompile(`(?i)\b(4320p|2160p|1440p|1080p|1080i|720p|576p|480p|360p|240p|4k|8k|uhd|fhd|hd|sd|x264|x265|h264|h265|hevc|avc|av1|vp9|webrip|web[\s._-]*dl|bluray|brrip|bdrip|dvdrip|hdrip|remux|aac|ac3|eac3|dts|mp3|10bit|8bit|hdr|sdr)\b`)
	reSep        = regexp.MustCompile(`[\s._\-()\[\]{}]+`)
	reParenNum   = regexp.MustCompile(`\s*\(\d+\)\s*$`)
)

// normalizeName produces a lowercase canonical stem for fuzzy duplicate hints.
func normalizeName(name string) string {
	base := filepath.Base(name)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	stem = strings.ToLower(stem)
	stem = reParenNum.ReplaceAllString(stem, "")
	for i := 0; i < 2; i++ {
		stem = reCopySuffix.ReplaceAllString(stem, "")
	}
	stem = reSep.ReplaceAllString(stem, " ")
	stem = reResToken.ReplaceAllString(stem, " ")
	stem = strings.Join(strings.Fields(stem), " ")
	return stem
}

// probeFile extracts duration, resolution, and codec using pure-Go header parsing.
// It reads only small header regions and never loads media bodies into memory.
func probeFile(path string) (MediaMeta, bool) {
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(path), "."))
	f, err := os.Open(path)
	if err != nil {
		return MediaMeta{Dur: -1}, false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return MediaMeta{Dur: -1}, false
	}
	size := st.Size()
	switch ext {
	case "mp4", "m4v", "mov", "3gp", "3g2":
		if m, ok := probeMP4(f, size); ok {
			return m, true
		}
	case "mkv", "webm":
		if m, ok := probeEBML(f, size); ok {
			return m, true
		}
	case "avi":
		if m, ok := probeAVI(f, size); ok {
			return m, true
		}
	}
	return MediaMeta{Dur: -1}, false
}

// ---------- ISO BMFF (MP4 / MOV / M4V / 3GP) ----------

func probeMP4(r io.ReadSeeker, fileSize int64) (MediaMeta, bool) {
	var m MediaMeta
	var off int64
	var hdr [16]byte
	for off+8 <= fileSize {
		if _, err := r.Seek(off, io.SeekStart); err != nil {
			break
		}
		if _, err := io.ReadFull(r, hdr[:8]); err != nil {
			break
		}
		boxSize := int64(binary.BigEndian.Uint32(hdr[0:4]))
		boxType := string(hdr[4:8])
		hdrLen := int64(8)
		if boxSize == 1 {
			if _, err := io.ReadFull(r, hdr[8:16]); err != nil {
				break
			}
			boxSize = int64(binary.BigEndian.Uint64(hdr[8:16]))
			hdrLen = 16
		} else if boxSize == 0 {
			boxSize = fileSize - off
		}
		if boxSize < hdrLen || off+boxSize > fileSize {
			break
		}
		if boxType == "moov" {
			// Cap moov read at 16 MiB to stay router-safe.
			payloadLen := boxSize - hdrLen
			if payloadLen > 16<<20 {
				return m, false
			}
			buf := make([]byte, payloadLen)
			if _, err := io.ReadFull(r, buf); err != nil {
				return m, false
			}
			parseMoov(buf, &m)
			return m, m.Dur > 0 || (m.W > 0 && m.H > 0)
		}
		off += boxSize
	}
	return m, false
}

func parseMoov(buf []byte, m *MediaMeta) {
	walkBoxes(buf, func(btype string, payload []byte) {
		switch btype {
		case "mvhd":
			if d := parseMvhd(payload); d > 0 && m.Dur <= 0 {
				m.Dur = d
			}
		case "trak":
			var w, h int
			var codec string
			var isVideo bool
			walkBoxes(payload, func(tt string, tp []byte) {
				switch tt {
				case "tkhd":
					tw, th := parseTkhd(tp)
					if tw > 0 && th > 0 {
						w, h = tw, th
					}
				case "mdia":
					walkBoxes(tp, func(mt string, mp []byte) {
						switch mt {
						case "hdlr":
							if len(mp) >= 12 && string(mp[8:12]) == "vide" {
								isVideo = true
							}
						case "minf":
							walkBoxes(mp, func(nt string, np []byte) {
								if nt == "stbl" {
									walkBoxes(np, func(st string, sp []byte) {
										if st == "stsd" && len(sp) >= 16 {
											codec = parseStsdCodec(sp)
										}
									})
								}
							})
						}
					})
				}
			})
			if isVideo && (w > 0 || h > 0) && (w*h >= m.W*m.H) {
				m.W, m.H = w, h
				if codec != "" {
					m.Codec = codec
				}
			}
		}
	})
}

func walkBoxes(buf []byte, fn func(btype string, payload []byte)) {
	for off := 0; off+8 <= len(buf); {
		sz := int64(binary.BigEndian.Uint32(buf[off : off+4]))
		bt := string(buf[off+4 : off+8])
		hl := int64(8)
		if sz == 1 {
			if off+16 > len(buf) {
				return
			}
			sz = int64(binary.BigEndian.Uint64(buf[off+8 : off+16]))
			hl = 16
		} else if sz == 0 {
			sz = int64(len(buf) - off)
		}
		if sz < hl || int64(off)+sz > int64(len(buf)) {
			return
		}
		fn(bt, buf[off+int(hl):off+int(sz)])
		off += int(sz)
	}
}

func parseMvhd(p []byte) float64 {
	if len(p) < 20 {
		return 0
	}
	ver := p[0]
	if ver == 1 {
		if len(p) < 32 {
			return 0
		}
		ts := binary.BigEndian.Uint32(p[20:24])
		dur := binary.BigEndian.Uint64(p[24:32])
		if ts == 0 {
			return 0
		}
		return float64(dur) / float64(ts)
	}
	ts := binary.BigEndian.Uint32(p[12:16])
	dur := binary.BigEndian.Uint32(p[16:20])
	if ts == 0 {
		return 0
	}
	return float64(dur) / float64(ts)
}

func parseTkhd(p []byte) (int, int) {
	if len(p) < 84 {
		return 0, 0
	}
	ver := p[0]
	off := 76
	if ver == 1 {
		off = 88
	}
	if len(p) < off+8 {
		return 0, 0
	}
	wFixed := binary.BigEndian.Uint32(p[off : off+4])
	hFixed := binary.BigEndian.Uint32(p[off+4 : off+8])
	w := int(wFixed >> 16)
	h := int(hFixed >> 16)
	// Handle 90/270 degree rotation matrix stored right before width/height.
	matOff := off - 36
	if matOff >= 0 && len(p) >= matOff+20 {
		a := int32(binary.BigEndian.Uint32(p[matOff : matOff+4]))
		b := int32(binary.BigEndian.Uint32(p[matOff+4 : matOff+8]))
		if a == 0 && b != 0 {
			w, h = h, w
		}
	}
	if w > 16384 || h > 16384 {
		return 0, 0
	}
	return w, h
}

func parseStsdCodec(p []byte) string {
	// version(1)+flags(3)+entryCount(4)+size(4)+fourcc(4)
	if len(p) < 16 {
		return ""
	}
	fourcc := string(p[12:16])
	switch fourcc {
	case "avc1", "avc3":
		return "h264"
	case "hvc1", "hev1":
		return "hevc"
	case "vp09":
		return "vp9"
	case "vp08":
		return "vp8"
	case "av01":
		return "av1"
	case "mp4v":
		return "mpeg4"
	default:
		return strings.TrimSpace(strings.ToLower(fourcc))
	}
}

// ---------- MKV / WebM (EBML) ----------

func probeEBML(r io.ReadSeeker, fileSize int64) (MediaMeta, bool) {
	var m MediaMeta
	readLen := int64(256 << 10) // Read first 256 KB (covers Info + Tracks in almost all MKV/WebM files).
	if fileSize < readLen {
		readLen = fileSize
	}
	buf := make([]byte, readLen)
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return m, false
	}
	n, err := io.ReadFull(r, buf)
	if err != nil && n < 32 {
		return m, false
	}
	buf = buf[:n]
	// Check EBML header magic 0x1A45DFA3.
	if len(buf) < 4 || buf[0] != 0x1A || buf[1] != 0x45 || buf[2] != 0xDF || buf[3] != 0xA3 {
		return m, false
	}
	tsScale := uint64(1000000) // default 1ms in ns
	var rawDur float64
	pos := 0
	for pos < len(buf) {
		id, n1 := readEBMLID(buf[pos:])
		if n1 <= 0 {
			break
		}
		pos += n1
		sz, n2 := readEBMLSize(buf[pos:])
		if n2 <= 0 {
			break
		}
		pos += n2
		if id == 0x18538067 { // Segment (master container, descend without skipping)
			continue
		}
		if sz == math.MaxUint64 {
			continue
		}
		end := pos + int(sz)
		if end > len(buf) || end < pos {
			if id == 0x1549A966 || id == 0x1654AE6B || id == 0xAE || id == 0xE0 {
				// Partial container at end of read window; still scan inside.
				end = len(buf)
			} else {
				break
			}
		}
		switch id {
		case 0x1549A966: // Info
			parseEBMLInfo(buf[pos:end], &tsScale, &rawDur)
		case 0x1654AE6B: // Tracks
			parseEBMLTracks(buf[pos:end], &m)
		}
		pos = end
	}
	if rawDur > 0 && tsScale > 0 {
		m.Dur = (rawDur * float64(tsScale)) / 1e9
	}
	return m, m.Dur > 0 || (m.W > 0 && m.H > 0)
}

func parseEBMLInfo(buf []byte, tsScale *uint64, rawDur *float64) {
	pos := 0
	for pos < len(buf) {
		id, n1 := readEBMLID(buf[pos:])
		if n1 <= 0 {
			return
		}
		pos += n1
		sz, n2 := readEBMLSize(buf[pos:])
		if n2 <= 0 || sz == math.MaxUint64 {
			return
		}
		pos += n2
		end := pos + int(sz)
		if end > len(buf) || end < pos {
			return
		}
		p := buf[pos:end]
		switch id {
		case 0x2AD7B1: // TimestampScale
			*tsScale = readEBMLUint(p)
		case 0x4489: // Duration (float32 or float64)
			if len(p) == 4 {
				*rawDur = float64(math.Float32frombits(binary.BigEndian.Uint32(p)))
			} else if len(p) == 8 {
				*rawDur = math.Float64frombits(binary.BigEndian.Uint64(p))
			}
		}
		pos = end
	}
}

func parseEBMLTracks(buf []byte, m *MediaMeta) {
	pos := 0
	for pos < len(buf) {
		id, n1 := readEBMLID(buf[pos:])
		if n1 <= 0 {
			return
		}
		pos += n1
		sz, n2 := readEBMLSize(buf[pos:])
		if n2 <= 0 || sz == math.MaxUint64 {
			return
		}
		pos += n2
		end := pos + int(sz)
		if end > len(buf) || end < pos {
			end = len(buf)
		}
		if id == 0xAE { // TrackEntry
			parseEBMLTrackEntry(buf[pos:end], m)
		}
		pos = end
	}
}

func parseEBMLTrackEntry(buf []byte, m *MediaMeta) {
	var isVideo bool
	var codec string
	var w, h int
	pos := 0
	for pos < len(buf) {
		id, n1 := readEBMLID(buf[pos:])
		if n1 <= 0 {
			break
		}
		pos += n1
		sz, n2 := readEBMLSize(buf[pos:])
		if n2 <= 0 || sz == math.MaxUint64 {
			break
		}
		pos += n2
		end := pos + int(sz)
		if end > len(buf) || end < pos {
			break
		}
		p := buf[pos:end]
		switch id {
		case 0x83: // TrackType (1 = video)
			if readEBMLUint(p) == 1 {
				isVideo = true
			}
		case 0x86: // CodecID
			codec = shortMKVCodec(string(bytes.TrimRight(p, "\x00")))
		case 0xE0: // Video settings
			vp := 0
			for vp < len(p) {
				vid, vn1 := readEBMLID(p[vp:])
				if vn1 <= 0 {
					break
				}
				vp += vn1
				vsz, vn2 := readEBMLSize(p[vp:])
				if vn2 <= 0 || vsz == math.MaxUint64 {
					break
				}
				vp += vn2
				vend := vp + int(vsz)
				if vend > len(p) || vend < vp {
					break
				}
				switch vid {
				case 0xB0: // PixelWidth
					w = int(readEBMLUint(p[vp:vend]))
				case 0xBA: // PixelHeight
					h = int(readEBMLUint(p[vp:vend]))
				}
				vp = vend
			}
		}
		pos = end
	}
	if isVideo && w > 0 && h > 0 && w*h >= m.W*m.H {
		m.W, m.H = w, h
		if codec != "" {
			m.Codec = codec
		}
	}
}

func shortMKVCodec(c string) string {
	switch c {
	case "V_MPEG4/ISO/AVC":
		return "h264"
	case "V_MPEGH/ISO/HEVC":
		return "hevc"
	case "V_VP9":
		return "vp9"
	case "V_VP8":
		return "vp8"
	case "V_AV1":
		return "av1"
	default:
		return strings.ToLower(strings.TrimPrefix(c, "V_"))
	}
}

func readEBMLID(b []byte) (uint64, int) {
	if len(b) == 0 || b[0] == 0 {
		return 0, 0
	}
	mask := byte(0x80)
	length := 1
	for length <= 4 && (b[0]&mask) == 0 {
		mask >>= 1
		length++
	}
	if length > 4 || length > len(b) {
		return 0, 0
	}
	var v uint64
	for i := 0; i < length; i++ {
		v = (v << 8) | uint64(b[i])
	}
	return v, length
}

func readEBMLSize(b []byte) (uint64, int) {
	if len(b) == 0 || b[0] == 0 {
		return 0, 0
	}
	mask := byte(0x80)
	length := 1
	for length <= 8 && (b[0]&mask) == 0 {
		mask >>= 1
		length++
	}
	if length > 8 || length > len(b) {
		return 0, 0
	}
	v := uint64(b[0] & (mask - 1))
	allOnes := v == uint64(mask-1)
	for i := 1; i < length; i++ {
		if b[i] != 0xFF {
			allOnes = false
		}
		v = (v << 8) | uint64(b[i])
	}
	if allOnes {
		return math.MaxUint64, length
	}
	return v, length
}

func readEBMLUint(b []byte) uint64 {
	var v uint64
	for _, x := range b {
		v = (v << 8) | uint64(x)
	}
	return v
}

// ---------- AVI (RIFF) ----------

func probeAVI(r io.ReadSeeker, fileSize int64) (MediaMeta, bool) {
	var m MediaMeta
	readLen := int64(4096)
	if fileSize < readLen {
		readLen = fileSize
	}
	buf := make([]byte, readLen)
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return m, false
	}
	n, err := io.ReadFull(r, buf)
	if err != nil && n < 64 {
		return m, false
	}
	buf = buf[:n]
	if string(buf[0:4]) != "RIFF" || string(buf[8:12]) != "AVI " {
		return m, false
	}
	idx := bytes.Index(buf, []byte("avih"))
	if idx < 0 || idx+48 > len(buf) {
		return m, false
	}
	p := buf[idx+8:] // skip "avih" + size(4)
	if len(p) < 40 {
		return m, false
	}
	usPerFrame := binary.LittleEndian.Uint32(p[0:4])
	totalFrames := binary.LittleEndian.Uint32(p[16:20])
	w := int(binary.LittleEndian.Uint32(p[32:36]))
	h := int(binary.LittleEndian.Uint32(p[36:40]))
	if usPerFrame > 0 && totalFrames > 0 {
		m.Dur = float64(usPerFrame) * float64(totalFrames) / 1e6
	}
	if w > 0 && w <= 16384 && h > 0 && h <= 16384 {
		m.W, m.H = w, h
	}
	return m, m.Dur > 0 || (m.W > 0 && m.H > 0)
}
