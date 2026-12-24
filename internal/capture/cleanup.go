package capture

import (
	"context"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lucasdevco/tokenhub/internal/database/queries"
)

const (
	DefaultCleanupInterval = time.Hour
	cleanupBatch           = 256
)

type CleanupStats struct {
	FilesRemoved   int
	RecordsRemoved int
}

func isCaptureFile(name string) bool {
	return name != "" && filepath.Base(name) == name && !strings.ContainsAny(name, `/\:`) &&
		(strings.HasSuffix(name, "_metadata.jsonl") || strings.HasSuffix(name, ".bin"))
}

// StartCleanup runs an immediate cleanup pass and schedules periodic cleanup
// for capture files older than retentionDays. A non-positive retentionDays
// disables automatic cleanup.
func (r *Recorder) StartCleanup(retentionDays int, interval time.Duration) {
	if retentionDays <= 0 {
		return
	}
	if interval <= 0 {
		interval = DefaultCleanupInterval
	}
	r.mu.Lock()
	if r.stopping || r.cleanupCancel != nil {
		r.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	r.cleanupCancel = cancel
	r.cleanupDone = done
	r.cleanupRunning = true
	r.mu.Unlock()

	go func() {
		defer func() {
			r.mu.Lock()
			r.cleanupRunning = false
			close(done)
			if r.stopping && len(r.active) == 0 {
				_ = r.closeIndexLocked()
			}
			r.mu.Unlock()
		}()
		r.runCleanupPass(ctx, retentionDays)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				r.runCleanupPass(ctx, retentionDays)
			}
		}
	}()
}

func (r *Recorder) runCleanupPass(ctx context.Context, retentionDays int) {
	cutoff := time.Now().Add(-time.Duration(retentionDays) * 24 * time.Hour)
	stats, err := r.CleanupExpired(ctx, cutoff)
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		log.Printf("[capture] cleanup error: %v", err)
	}
	if stats.FilesRemoved > 0 || stats.RecordsRemoved > 0 {
		log.Printf("[capture] cleanup: removed %d expired log files and %d index records (retention: %d days)", stats.FilesRemoved, stats.RecordsRemoved, retentionDays)
	}
}

// CleanupExpired removes capture files older than cutoff and reconciles expired
// index rows in the database. Non-capture files and symlinks are never touched.
func (r *Recorder) CleanupExpired(ctx context.Context, cutoff time.Time) (CleanupStats, error) {
	var stats CleanupStats
	if err := r.cleanupDiskFiles(ctx, cutoff, &stats); err != nil {
		return stats, err
	}
	if err := r.cleanupExpiredRecords(ctx, cutoff, &stats); err != nil {
		return stats, err
	}
	if err := r.cleanupExpiredFilesIndex(ctx, cutoff, &stats); err != nil {
		return stats, err
	}
	return stats, nil
}

func (r *Recorder) cleanupDiskFiles(ctx context.Context, cutoff time.Time, stats *CleanupStats) error {
	dir, err := os.Open(r.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer dir.Close()

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		names, readErr := dir.Readdirnames(cleanupBatch)
		var removed []string
		for _, name := range names {
			if !isCaptureFile(name) {
				continue
			}
			path := filepath.Join(r.dir, name)
			info, err := os.Lstat(path)
			if err != nil || !info.Mode().IsRegular() || !info.ModTime().Before(cutoff) {
				continue
			}
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				continue
			}
			removed = append(removed, name)
		}
		if len(removed) > 0 {
			recordsDeleted, err := r.deleteIndexedNames(ctx, removed)
			stats.FilesRemoved += len(removed)
			stats.RecordsRemoved += recordsDeleted
			if err != nil {
				return err
			}
		}
		if readErr == io.EOF {
			return nil
		}
		if readErr != nil {
			return readErr
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
}

func (r *Recorder) cleanupExpiredRecords(ctx context.Context, cutoff time.Time, stats *CleanupStats) error {
	after := ""
	cutoffNS := cutoff.UnixNano()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		names, err := r.index.Q.ExpiredRecords(ctx, queries.ExpiredRecordsParams{
			Source:    r.dir,
			Cutoff:    cutoffNS,
			AfterName: after,
			PageSize:  cleanupBatch,
		})
		if err != nil {
			return err
		}
		if len(names) == 0 {
			return nil
		}
		var stale []string
		for _, name := range names {
			after = name
			if !isCaptureFile(name) {
				continue
			}
			removedOnDisk, ok := r.removeIfExpired(filepath.Join(r.dir, name), cutoff)
			if !ok {
				continue
			}
			if removedOnDisk {
				stats.FilesRemoved++
			}
			stale = append(stale, name)
		}
		if len(stale) > 0 {
			recordsDeleted, err := r.deleteIndexedNames(ctx, stale)
			stats.RecordsRemoved += recordsDeleted
			if err != nil {
				return err
			}
		}
		if len(names) < cleanupBatch {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
}

func (r *Recorder) cleanupExpiredFilesIndex(ctx context.Context, cutoff time.Time, stats *CleanupStats) error {
	after := ""
	cutoffNS := cutoff.UnixNano()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		names, err := r.index.Q.ExpiredFiles(ctx, queries.ExpiredFilesParams{
			Source:    r.dir,
			Cutoff:    cutoffNS,
			AfterName: after,
			PageSize:  cleanupBatch,
		})
		if err != nil {
			return err
		}
		if len(names) == 0 {
			return nil
		}
		var stale []string
		for _, name := range names {
			after = name
			if !isCaptureFile(name) {
				continue
			}
			removedOnDisk, ok := r.removeIfExpired(filepath.Join(r.dir, name), cutoff)
			if !ok {
				continue
			}
			if removedOnDisk {
				stats.FilesRemoved++
			}
			stale = append(stale, name)
		}
		if len(stale) > 0 {
			recordsDeleted, err := r.deleteIndexedNames(ctx, stale)
			stats.RecordsRemoved += recordsDeleted
			if err != nil {
				return err
			}
		}
		if len(names) < cleanupBatch {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
}

// removeIfExpired reports whether the file was removed from disk and whether
// the index entry is safe to delete (missing on disk or expired and removed).
func (r *Recorder) removeIfExpired(path string, cutoff time.Time) (removedOnDisk bool, safeToDeleteIndex bool) {
	info, err := os.Lstat(path)
	if err != nil {
		return false, os.IsNotExist(err)
	}
	if !info.Mode().IsRegular() || !info.ModTime().Before(cutoff) {
		return false, false
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return false, false
	}
	return true, true
}

func (r *Recorder) deleteIndexedNames(ctx context.Context, names []string) (int, error) {
	tx, err := r.index.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	q := r.index.Q.WithTx(tx)
	recordsDeleted := 0
	for _, name := range names {
		if strings.HasSuffix(name, "_metadata.jsonl") {
			if err := q.DeleteRecord(ctx, queries.DeleteRecordParams{MetadataFile: name, Source: r.dir}); err != nil {
				return 0, err
			}
			recordsDeleted++
		}
		if err := q.DeleteFile(ctx, queries.DeleteFileParams{Name: name, Source: r.dir}); err != nil {
			return 0, err
		}
		if err := q.DeletePendingByName(ctx, queries.DeletePendingByNameParams{Source: r.dir, Name: name}); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return recordsDeleted, nil
}
