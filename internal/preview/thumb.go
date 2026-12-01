// Package preview generates and caches preview resources (image thumbnails).
// Caches live on disk and in a bounded memory LRU.
package preview

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/golang-lru/v2"
	_ "golang.org/x/image/bmp"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
	_ "image/gif"
)

// DefaultThumbSize is the thumbnail edge length when not requested.
const DefaultThumbSize = 384

// defaultCacheMB is the disk budget used when the config leaves CacheMB unset.
const defaultCacheMB = 512

// ErrUnsupported indicates the file cannot be previewed as an image.
var ErrUnsupported = errors.New("unsupported image format")

// Service caches generated preview resources.
type Service struct {
	cacheDir string
	lru      *lru.Cache[string, []byte]
	ff       *ffmpegRunner
	// maxBytes is the on-disk budget for cached thumbnails; mu guards
	// cacheBytes, so a trim and a concurrent write never disagree about the
	// total (each pass rescans the tree, which keeps the estimate honest).
	maxBytes   int64
	mu         sync.Mutex
	cacheBytes int64
}

// Options configures the preview cache.
type Options struct {
	CacheDir      string
	MemoryEntries int   // memory LRU capacity
	CacheMB       int64 // on-disk cache budget; <= 0 means defaultCacheMB
}

func New(opt Options) (*Service, error) {
	if err := os.MkdirAll(filepath.Join(opt.CacheDir, "thumb"), 0o755); err != nil {
		return nil, err
	}
	n := opt.MemoryEntries
	if n <= 0 {
		n = 512
	}
	lru, err := lru.New[string, []byte](n)
	if err != nil {
		return nil, err
	}
	maxBytes := opt.CacheMB << 20
	if maxBytes <= 0 {
		maxBytes = defaultCacheMB << 20
	}
	s := &Service{cacheDir: opt.CacheDir, lru: lru, ff: newFFmpeg(4), maxBytes: maxBytes}
	// Seed the estimate once so the first writes do not assume an empty cache.
	if _, total, err := scanCache(filepath.Join(opt.CacheDir, "thumb")); err == nil {
		s.cacheBytes = total
	}
	return s, nil
}

// Thumb generates a JPEG thumbnail for an image file, reusing the memory or
// disk cache when available. The thumbnail fits within a `size`x`size` box;
// lower `quality` (1-100) yields smaller/faster JPEG output.
func (s *Service) Thumb(imagePath string, size, quality int) ([]byte, error) {
	if size <= 0 {
		size = DefaultThumbSize
	}
	if quality <= 0 || quality > 100 {
		quality = 82
	}
	pathHash := shortHash(imagePath)
	fi, err := os.Stat(imagePath)
	if err != nil {
		return nil, err
	}
	// Cheap metadata key (mtime + size): fetching cache hits costs one stat,
	// not a full read of the source image for hashing.
	contentRef := fmt.Sprintf("%d_%d", fi.ModTime().UnixNano(), fi.Size())
	key := fmt.Sprintf("thumb/%s/%s/%d/%d.jpg", pathHash, contentRef, size, quality)

	if b, ok := s.lru.Get(key); ok {
		return b, nil
	}
	disk := filepath.Join(s.cacheDir, key)
	if b, err := os.ReadFile(disk); err == nil {
		// Refresh the mtime so the size-based trim treats this entry as
		// recently used, not as recently created.
		now := time.Now()
		_ = os.Chtimes(disk, now, now)
		s.lru.Add(key, b)
		return b, nil
	}

	thumb, err := s.generateThumb(imagePath, size, quality)
	if err != nil {
		return nil, err
	}
	if err := writeCacheFile(disk, thumb); err == nil {
		s.noteWritten(int64(len(thumb)))
	}
	s.lru.Add(key, thumb)
	return thumb, nil
}

// noteWritten accounts for one new cache file and trims the cache when it is
// close to its budget. The check itself is O(1); the expensive scan only runs
// past 90% usage, so a steady stream of hits stays cheap.
func (s *Service) noteWritten(n int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cacheBytes += n
	if s.cacheBytes <= s.maxBytes-s.maxBytes/10 {
		return
	}
	// Trim well below the budget: rescanning the whole tree on every following
	// write would be the O(n)-per-request cost this guard exists to avoid.
	if _, remaining, err := purgeDir(filepath.Join(s.cacheDir, "thumb"), s.maxBytes*7/10); err == nil {
		s.cacheBytes = remaining
	}
}

// Purge trims the on-disk thumbnail cache back to its configured budget,
// deleting the least recently modified entries first. It is safe to call from
// a background loop and ignores files that disappear mid-walk.
func (s *Service) Purge() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	removed, remaining, err := purgeDir(filepath.Join(s.cacheDir, "thumb"), s.maxBytes)
	if err == nil {
		s.cacheBytes = remaining
	}
	return removed, err
}

// Purge removes the oldest files under root until their total size fits in
// maxBytes. Cached thumbnails are keyed by source path, so a deleted source
// only leaves a stale entry behind; calling this reclaims those entries by
// age without needing to know which sources still exist.
func Purge(root string, maxBytes int64) (removed int, err error) {
	removed, _, err = purgeDir(root, maxBytes)
	return removed, err
}

// generateThumb picks the ffmpeg fast path (no EXIF orientation needed) or
// falls back to the pure-Go decoder.
func (s *Service) generateThumb(imagePath string, size, quality int) ([]byte, error) {
	// ffmpeg renders without applying EXIF orientation; route EXIF-oriented
	// images through the Go path which normalizes them first.
	if readOrientation(imagePath) <= 1 {
		if b, ok := s.ff.fastThumbBytes(imagePath, size, quality); ok {
			return b, nil
		}
	}
	return renderThumb(imagePath, size, quality)
}

// writeCacheFile stores bytes at path through a temporary sibling and a
// rename, so a reader never sees a half-written thumbnail and a crash cannot
// leave a truncated cache hit behind. The temp name is unique per write, so
// neither a concurrent trim nor the next generation deletes the wrong file.
func writeCacheFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-thumb-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// cacheFile is one cached thumbnail as seen by the size accounting.
type cacheFile struct {
	path  string
	size  int64
	mtime time.Time
}

// scanCache collects every cached thumbnail under root with its size and
// modification time. Files that vanish mid-walk (a concurrent purge or an
// Invalidate) are skipped rather than reported as errors.
func scanCache(root string) ([]cacheFile, int64, error) {
	var files []cacheFile
	var total int64
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, fs.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".jpg") {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		files = append(files, cacheFile{path: p, size: info.Size(), mtime: info.ModTime()})
		total += info.Size()
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return files, total, nil
	}
	return files, total, err
}

// purgeDir deletes the oldest cached thumbnails under root until the remainder
// fits in maxBytes, returning how many files were removed and the size left.
// Temporary files are never candidates: a writer is still using them.
func purgeDir(root string, maxBytes int64) (removed int, remaining int64, err error) {
	files, total, err := scanCache(root)
	if err != nil {
		return 0, 0, err
	}
	if total <= maxBytes {
		return 0, total, nil
	}
	// Least recently modified first: mtime order is the LRU signal here, and a
	// cache hit refreshes it, so images browsed recently survive a trim.
	sort.Slice(files, func(i, j int) bool { return files[i].mtime.Before(files[j].mtime) })
	for _, f := range files {
		if total <= maxBytes {
			break
		}
		if err := os.Remove(f.path); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				total -= f.size
				continue
			}
			return removed, total, err
		}
		total -= f.size
		removed++
	}
	return removed, total, nil
}

// Invalidate removes every cached thumbnail for imagePath (across sizes and
// qualities) so the next request regenerates it from the current file bytes.
// Call it after overwriting an image (e.g. rotation).
func (s *Service) Invalidate(imagePath string) error {
	prefix := "thumb/" + shortHash(imagePath) + "/"
	dir := filepath.Join(s.cacheDir, "thumb", shortHash(imagePath))
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	for _, k := range s.lru.Keys() {
		if len(k) > len(prefix) && k[:len(prefix)] == prefix {
			s.lru.Remove(k)
		}
	}
	return nil
}

func shortHash(path string) string {
	sum := sha256.Sum256([]byte(path))
	return hex.EncodeToString(sum[:8])
}

func renderThumb(imagePath string, size, quality int) ([]byte, error) {
	src, err := os.Open(imagePath)
	if err != nil {
		return nil, err
	}
	defer src.Close()

	img, _, err := image.Decode(src)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnsupported, err)
	}
	// Match browser display: honor EXIF orientation so thumbnails align with
	// the raw preview.
	img = orientExif(imagePath, img)
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w == 0 || h == 0 {
		return nil, ErrUnsupported
	}
	scale := float64(size) / float64(max(w, h))
	if scale >= 1 {
		scale = 1 // never upscale
	}
	dw := max(1, int(float64(w)*scale))
	dh := max(1, int(float64(h)*scale))

	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	// ApproxBiLinear is much faster than CatmullRom; visually equivalent at
	// thumbnail sizes.
	draw.ApproxBiLinear.Scale(dst, dst.Bounds(), img, b, draw.Over, nil)

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: quality}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// SupportedImage reports whether an extension can be previewed as an image.
func SupportedImage(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".bmp":
		return true
	}
	return false
}
