package cache

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

const (
	// DefaultEvictInterval is how often the evictor sweeps the cache.
	DefaultEvictInterval = 5 * time.Minute

	// evictLowWaterFraction is the fraction of the budget we evict down to once
	// the cache exceeds it. The gap (hysteresis) avoids evicting on every sweep.
	evictLowWaterFraction = 0.90

	// orphanAge is how long a temp or staging file must sit untouched before it
	// counts as left behind by a crash. A download in progress is written to at
	// least once per stall timeout, so an hour of silence is far beyond any live
	// one — including those of other replicas sharing an RWX volume, which rules
	// out simply wiping the staging directory at startup.
	orphanAge = time.Hour
)

// EvictorMetrics records eviction observability. Pass NopEvictorMetrics{} to
// disable.
type EvictorMetrics interface {
	// CacheSize reports the total bytes on disk: measured by a sweep, estimated
	// after a write in between.
	CacheSize(bytes int64)
	// Evicted reports files and bytes removed by a sweep.
	Evicted(files int, bytes int64)
}

// NopEvictorMetrics is a no-op EvictorMetrics.
type NopEvictorMetrics struct{}

// CacheSize implements EvictorMetrics and does nothing.
func (NopEvictorMetrics) CacheSize(int64) {}

// Evicted implements EvictorMetrics and does nothing.
func (NopEvictorMetrics) Evicted(int, int64) {}

// Evictor is the local cache's housekeeper. On every sweep it measures the
// cache, removes temp files orphaned by a crash, and — when a budget is set —
// deletes least-recently-used files (by mtime, which Local touches on every
// read) until the cache fits.
//
// It is safe to run alongside reads and writes: deleting a file a reader already
// opened is harmless on Unix, and a deleted-then-requested object is simply
// re-fetched as a miss.
type Evictor struct {
	root     string
	maxBytes int64 // zero or less: measure and clean up, but never evict
	interval time.Duration
	skipDir  string // staging dir, excluded from the cache size
	metrics  EvictorMetrics
	log      *slog.Logger

	// size estimates the cache between sweeps: the last measurement plus what
	// has been written since.
	size atomic.Int64
	// nudge asks Run for a sweep ahead of schedule.
	nudge chan struct{}
}

// NewEvictor returns an Evictor for the cache rooted at root with the given byte
// budget. A non-positive maxBytes disables eviction but not the housekeeping.
func NewEvictor(root string, maxBytes int64, metrics EvictorMetrics, log *slog.Logger) *Evictor {
	if metrics == nil {
		metrics = NopEvictorMetrics{}
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		abs = root
	}
	return &Evictor{
		root:     abs,
		maxBytes: maxBytes,
		interval: DefaultEvictInterval,
		skipDir:  filepath.Join(abs, ".staging"),
		metrics:  metrics,
		log:      log,
		nudge:    make(chan struct{}, 1),
	}
}

// Grew tells the evictor that n bytes were written to the cache. Crossing the
// budget triggers a sweep right away: at the regular interval alone, a cold
// start can fill the headroom between budget and volume within minutes, and a
// full volume fails every download until the next sweep comes around.
func (e *Evictor) Grew(n int64) {
	size := e.size.Add(n)
	e.metrics.CacheSize(size)
	if e.maxBytes > 0 && size > e.maxBytes {
		select {
		case e.nudge <- struct{}{}:
		default: // one is already queued
		}
	}
}

// Run sweeps once immediately, then every interval or when nudged, until ctx is
// cancelled.
func (e *Evictor) Run(ctx context.Context) {
	e.log.Info("cache housekeeping started", "max_bytes", e.maxBytes, "interval", e.interval)
	e.sweep()
	t := time.NewTicker(e.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-e.nudge:
		}
		e.sweep()
	}
}

type fileEntry struct {
	path string
	size int64
	mod  time.Time
}

// sweep measures the cache, reports its size, and — if over budget — evicts the
// least-recently-used files down to the low-water mark.
//
// The common case (under budget) only sums file sizes; the more expensive
// collection of a sorted file list happens only when an eviction is actually
// needed.
func (e *Evictor) sweep() {
	e.removeOrphans()

	before := e.size.Load()
	total, err := e.totalSize()
	if err != nil {
		e.log.Warn("cache evictor scan failed", "err", err)
		return
	}
	// Correct the estimate rather than overwrite it, so that what was written
	// during the scan still counts. Counting it twice only costs an extra sweep.
	e.size.Add(total - before)
	e.metrics.CacheSize(total)
	if e.maxBytes <= 0 || total <= e.maxBytes {
		return
	}

	files, total, err := e.collectFiles()
	if err != nil {
		e.log.Warn("cache evictor scan failed", "err", err)
		return
	}

	target := int64(float64(e.maxBytes) * evictLowWaterFraction)
	// Oldest mtime first => least recently used first.
	sort.Slice(files, func(i, j int) bool { return files[i].mod.Before(files[j].mod) })

	var (
		evictedFiles int
		evictedBytes int64
	)
	for _, f := range files {
		if total <= target {
			break
		}
		if err := os.Remove(f.path); err != nil {
			e.log.Warn("cache evict failed", "path", f.path, "err", err)
			continue
		}
		total -= f.size
		evictedBytes += f.size
		evictedFiles++
	}

	if evictedFiles > 0 {
		e.metrics.Evicted(evictedFiles, evictedBytes)
		e.size.Add(-evictedBytes)
		e.metrics.CacheSize(total)
		e.log.Info("cache eviction", "files", evictedFiles, "bytes", evictedBytes, "remaining_bytes", total)
	}
}

// removeOrphans deletes temp and staging files whose writer is long gone. They
// count towards neither the reported size nor the budget, so without this a
// process that keeps getting killed mid-download fills the volume with files
// nothing will ever evict.
func (e *Evictor) removeOrphans() {
	var (
		cutoff = time.Now().Add(-orphanAge)
		files  int
		bytes  int64
	)
	_ = e.walk(func(path string, d fs.DirEntry) error {
		if d.IsDir() {
			return nil
		}
		if filepath.Dir(path) != e.skipDir && !strings.HasPrefix(d.Name(), tempPrefix) {
			return nil
		}
		info, err := d.Info()
		if err != nil || !info.Mode().IsRegular() || info.ModTime().After(cutoff) {
			return nil
		}
		if err := os.Remove(path); err != nil {
			e.log.Warn("could not remove orphaned temp file", "path", path, "err", err)
			return nil
		}
		files++
		bytes += info.Size()
		return nil
	})
	if files > 0 {
		e.log.Info("removed temp files orphaned by a crash", "files", files, "bytes", bytes)
	}
}

// walk visits everything under the root. An entry that cannot be read is skipped
// rather than ending the walk: a volume's lost+found directory, readable only by
// root, would otherwise disable eviction for good.
func (e *Evictor) walk(visit func(path string, d fs.DirEntry) error) error {
	return filepath.WalkDir(e.root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == e.root {
				return err
			}
			if !errors.Is(err, fs.ErrNotExist) { // not just a race with a delete
				e.log.Debug("cache scan skipped an unreadable entry", "path", path, "err", err)
			}
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		return visit(path, d)
	})
}

// walkFiles invokes visit for every cached file under the root, excluding the
// staging dir and in-progress temp files.
func (e *Evictor) walkFiles(visit func(path string, info fs.FileInfo)) error {
	return e.walk(func(path string, d fs.DirEntry) error {
		if d.IsDir() {
			if path == e.skipDir {
				return fs.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(d.Name(), tempPrefix) {
			return nil // an atomic Put in progress
		}
		info, err := d.Info()
		if err != nil {
			return nil // raced with a delete; skip
		}
		visit(path, info)
		return nil
	})
}

// totalSize sums the size of all cached files. This is the cheap common-path
// measurement: it allocates nothing per file.
func (e *Evictor) totalSize() (int64, error) {
	var total int64
	err := e.walkFiles(func(_ string, info fs.FileInfo) {
		total += info.Size()
	})
	return total, err
}

// collectFiles returns every cached file with its size and mtime, plus the
// total. Only called when an eviction is actually needed.
func (e *Evictor) collectFiles() ([]fileEntry, int64, error) {
	var (
		files []fileEntry
		total int64
	)
	err := e.walkFiles(func(path string, info fs.FileInfo) {
		files = append(files, fileEntry{path: path, size: info.Size(), mod: info.ModTime()})
		total += info.Size()
	})
	return files, total, err
}
