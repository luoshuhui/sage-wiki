package compiler

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"

	"github.com/xoai/sage-wiki/internal/log"
)

const (
	stageEmbedsMagic   = "SWEM"
	stageEmbedsVersion = uint32(1)
	stageEmbedsMaxDims = 65536
)

type stageEmbedsMeta struct {
	SourceHash   string `json:"source_hash"`
	Model        string `json:"model"`
	Dimensions   int    `json:"dimensions"`
	ChunkSize    int    `json:"chunk_size"`
	ChunkOverlap int    `json:"chunk_overlap"`
	TotalChunks  int    `json:"total_chunks"`
}

type stageEmbedsLog struct {
	f    *os.File
	path string
}

func stageEmbedsPath(projectDir, sourcePath string) string {
	h := sha256.Sum256([]byte(sourcePath))
	return filepath.Join(projectDir, ".sage", "stage-embeds", hex.EncodeToString(h[:8])+".bin")
}

func removeStageEmbeds(projectDir, sourcePath string) {
	if projectDir == "" || sourcePath == "" {
		return
	}
	_ = os.Remove(stageEmbedsPath(projectDir, sourcePath))
}

// openStageEmbeds opens or creates an append-only binary checkpoint file for
// Tier 1 chunk embeddings. Any valid already-persisted chunk vectors matching
// meta are returned so embedding resumes from where it stopped; truncated tail
// records from a crash are discarded and truncated away.
func openStageEmbeds(projectDir, sourcePath string, meta stageEmbedsMeta) (*stageEmbedsLog, [][]float32, int) {
	if projectDir == "" || sourcePath == "" || meta.TotalChunks <= 1 {
		return nil, nil, 0
	}
	p := stageEmbedsPath(projectDir, sourcePath)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		log.Warn("stage embeds: mkdir failed", "path", sourcePath, "error", err)
		return nil, nil, 0
	}

	if existing, validEnd, ok := readStageEmbeds(p, meta); ok {
		f, err := os.OpenFile(p, os.O_RDWR, 0o644)
		if err == nil {
			if st, serr := f.Stat(); serr == nil && st.Size() != validEnd {
				_ = f.Truncate(validEnd)
			}
			if _, serr := f.Seek(validEnd, 0); serr == nil {
				reused := 0
				for _, v := range existing {
					if v != nil {
						reused++
					}
				}
				return &stageEmbedsLog{f: f, path: p}, existing, reused
			}
			_ = f.Close()
		}
	}

	// Missing, incompatible, or corrupt: create fresh log with header.
	metaBytes, err := json.Marshal(meta)
	if err != nil {
		log.Warn("stage embeds: marshal meta failed", "path", sourcePath, "error", err)
		return nil, nil, 0
	}
	hdr := make([]byte, 12+len(metaBytes))
	copy(hdr[0:4], stageEmbedsMagic)
	binary.LittleEndian.PutUint32(hdr[4:8], stageEmbedsVersion)
	binary.LittleEndian.PutUint32(hdr[8:12], uint32(len(metaBytes)))
	copy(hdr[12:], metaBytes)

	f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o644)
	if err != nil {
		log.Warn("stage embeds: create failed", "path", sourcePath, "error", err)
		return nil, nil, 0
	}
	if _, err := f.Write(hdr); err != nil {
		_ = f.Close()
		_ = os.Remove(p)
		log.Warn("stage embeds: write header failed", "path", sourcePath, "error", err)
		return nil, nil, 0
	}
	return &stageEmbedsLog{f: f, path: p}, nil, 0
}

func readStageEmbeds(path string, want stageEmbedsMeta) ([][]float32, int64, bool) {
	data, err := os.ReadFile(path)
	if err != nil || len(data) < 12 {
		return nil, 0, false
	}
	if string(data[0:4]) != stageEmbedsMagic {
		return nil, 0, false
	}
	if binary.LittleEndian.Uint32(data[4:8]) != stageEmbedsVersion {
		return nil, 0, false
	}
	metaLen := int(binary.LittleEndian.Uint32(data[8:12]))
	headerEnd := 12 + metaLen
	if metaLen <= 0 || headerEnd > len(data) {
		return nil, 0, false
	}
	var got stageEmbedsMeta
	if err := json.Unmarshal(data[12:headerEnd], &got); err != nil {
		return nil, 0, false
	}
	if got != want {
		return nil, 0, false
	}

	vecs := make([][]float32, want.TotalChunks)
	off := headerEnd
	for off+8 <= len(data) {
		idx := int(binary.LittleEndian.Uint32(data[off : off+4]))
		dims := int(binary.LittleEndian.Uint32(data[off+4 : off+8]))
		if idx < 0 || idx >= want.TotalChunks || dims <= 0 || dims > stageEmbedsMaxDims {
			break
		}
		recSize := 8 + dims*4
		if off+recSize > len(data) {
			break
		}
		vec := make([]float32, dims)
		base := off + 8
		for j := 0; j < dims; j++ {
			vec[j] = math.Float32frombits(binary.LittleEndian.Uint32(data[base+j*4 : base+j*4+4]))
		}
		vecs[idx] = vec
		off += recSize
	}
	return vecs, int64(off), true
}

func (l *stageEmbedsLog) Append(idx int, vec []float32) error {
	if l == nil || l.f == nil || len(vec) == 0 {
		return nil
	}
	buf := make([]byte, 8+len(vec)*4)
	binary.LittleEndian.PutUint32(buf[0:4], uint32(idx))
	binary.LittleEndian.PutUint32(buf[4:8], uint32(len(vec)))
	for j, v := range vec {
		binary.LittleEndian.PutUint32(buf[8+j*4:12+j*4], math.Float32bits(v))
	}
	n, err := l.f.Write(buf)
	if err != nil {
		return err
	}
	if n != len(buf) {
		return fmt.Errorf("short write: %d/%d", n, len(buf))
	}
	return nil
}

func (l *stageEmbedsLog) Close() {
	if l == nil || l.f == nil {
		return
	}
	_ = l.f.Close()
	l.f = nil
}
