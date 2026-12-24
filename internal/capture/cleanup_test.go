package capture

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lucasdevco/tokenhub/internal/database"
	"github.com/lucasdevco/tokenhub/internal/database/queries"
)

func TestCleanupExpiredRemovesOldFilesAndIndexEntries(t *testing.T) {
	root := t.TempDir()
	logDir := filepath.Join(root, "logs")
	dbPath := database.Path(root)

	rec, err := NewRecorder(logDir, dbPath, false)
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}
	defer rec.Shutdown(context.Background())

	now := time.Now()
	oldTime := now.Add(-10 * 24 * time.Hour)
	newTime := now.Add(-1 * 24 * time.Hour)

	writeFileWithTime := func(name string, mod time.Time) {
		t.Helper()
		p := filepath.Join(rec.dir, name)
		if err := os.WriteFile(p, []byte("data"), 0600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatalf("chtimes %s: %v", name, err)
		}
	}

	oldMeta := "2026-01-01_00-00-00.000_old_metadata.jsonl"
	oldReq := "2026-01-01_00-00-00.000_old_request.bin"
	oldRes := "2026-01-01_00-00-00.000_old_response.bin"
	newMeta := "2026-01-10_00-00-00.000_new_metadata.jsonl"
	newReq := "2026-01-10_00-00-00.000_new_request.bin"
	unrelated := "notes.txt"
	orphanMeta := "2026-01-01_00-00-00.000_orphan_metadata.jsonl"
	orphanBin := "2026-01-01_00-00-00.000_orphan_response.bin"

	writeFileWithTime(oldMeta, oldTime)
	writeFileWithTime(oldReq, oldTime)
	writeFileWithTime(oldRes, oldTime)
	writeFileWithTime(newMeta, newTime)
	writeFileWithTime(newReq, newTime)
	writeFileWithTime(unrelated, oldTime)

	// Symlink with a capture-like name must never be removed.
	symlinkTarget := filepath.Join(root, "outside.bin")
	if err := os.WriteFile(symlinkTarget, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	symlinkName := "2026-01-01_00-00-00.000_link_request.bin"
	if err := os.Symlink(symlinkTarget, filepath.Join(rec.dir, symlinkName)); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	insertRecord := func(meta, key string, ts time.Time) {
		t.Helper()
		if err := rec.index.Q.PutRecord(ctx, queries.PutRecordParams{
			Source:       rec.dir,
			MetadataFile: meta,
			Key:          key,
			Started:      ts.UnixNano(),
			State:        "complete",
			Method:       "POST",
			Summary:      []byte(`{}`),
			Size:         4,
			Modified:     ts.UnixNano(),
			Watch:        0,
		}); err != nil {
			t.Fatalf("PutRecord %s: %v", meta, err)
		}
	}
	insertFile := func(name, owner string, ts time.Time) {
		t.Helper()
		if err := rec.index.Q.PutFile(ctx, queries.PutFileParams{
			Source:   rec.dir,
			Name:     name,
			Owner:    owner,
			Size:     4,
			Modified: ts.UnixNano(),
			Complete: 1,
		}); err != nil {
			t.Fatalf("PutFile %s: %v", name, err)
		}
	}

	insertRecord(oldMeta, "old", oldTime)
	insertFile(oldMeta, oldMeta, oldTime)
	insertFile(oldReq, oldMeta, oldTime)
	insertFile(oldRes, oldMeta, oldTime)

	insertRecord(newMeta, "new", newTime)
	insertFile(newMeta, newMeta, newTime)
	insertFile(newReq, newMeta, newTime)

	// Orphaned DB rows whose files were already deleted from disk.
	insertRecord(orphanMeta, "orphan", oldTime)
	insertFile(orphanMeta, orphanMeta, oldTime)
	insertFile(orphanBin, orphanMeta, oldTime)

	cutoff := now.Add(-7 * 24 * time.Hour)
	stats, err := rec.CleanupExpired(ctx, cutoff)
	if err != nil {
		t.Fatalf("CleanupExpired: %v", err)
	}
	if stats.FilesRemoved != 3 {
		t.Fatalf("FilesRemoved = %d, want 3", stats.FilesRemoved)
	}
	if stats.RecordsRemoved != 2 {
		t.Fatalf("RecordsRemoved = %d, want 2", stats.RecordsRemoved)
	}

	for _, removed := range []string{oldMeta, oldReq, oldRes} {
		if _, err := os.Stat(filepath.Join(rec.dir, removed)); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be deleted, err=%v", removed, err)
		}
	}
	for _, kept := range []string{newMeta, newReq, unrelated, symlinkName} {
		if _, err := os.Lstat(filepath.Join(rec.dir, kept)); err != nil {
			t.Fatalf("expected %s to be kept, err=%v", kept, err)
		}
	}

	// Verify DB state: old and orphan records/files are gone, new record/files remain.
	if _, err := rec.index.Q.GetMetadata(ctx, queries.GetMetadataParams{MetadataFile: oldMeta, Source: rec.dir}); err == nil {
		t.Fatal("expected old record to be deleted from DB")
	}
	if _, err := rec.index.Q.GetMetadata(ctx, queries.GetMetadataParams{MetadataFile: orphanMeta, Source: rec.dir}); err == nil {
		t.Fatal("expected orphan record to be deleted from DB")
	}
	if _, err := rec.index.Q.GetFile(ctx, queries.GetFileParams{Name: orphanBin, Source: rec.dir}); err == nil {
		t.Fatal("expected orphan file row to be deleted from DB")
	}
	if _, err := rec.index.Q.GetMetadata(ctx, queries.GetMetadataParams{MetadataFile: newMeta, Source: rec.dir}); err != nil {
		t.Fatalf("expected new record to remain in DB: %v", err)
	}
	if _, err := rec.index.Q.GetFile(ctx, queries.GetFileParams{Name: newReq, Source: rec.dir}); err != nil {
		t.Fatalf("expected new file row to remain in DB: %v", err)
	}
}

func TestStartCleanupRunsOnStartupAndShutsDownCleanly(t *testing.T) {
	root := t.TempDir()
	logDir := filepath.Join(root, "logs")
	dbPath := database.Path(root)

	rec, err := NewRecorder(logDir, dbPath, false)
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}

	oldFile := filepath.Join(rec.dir, "2026-01-01_00-00-00.000_auto_metadata.jsonl")
	if err := os.WriteFile(oldFile, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-10 * 24 * time.Hour)
	if err := os.Chtimes(oldFile, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	rec.StartCleanup(7, time.Hour)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(oldFile); os.IsNotExist(err) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(oldFile); !os.IsNotExist(err) {
		t.Fatalf("expected background startup cleanup to delete %s", oldFile)
	}

	if err := rec.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}

func TestStartCleanupDisabledWhenRetentionZero(t *testing.T) {
	root := t.TempDir()
	logDir := filepath.Join(root, "logs")
	dbPath := database.Path(root)

	rec, err := NewRecorder(logDir, dbPath, false)
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}
	defer rec.Shutdown(context.Background())

	oldFile := filepath.Join(rec.dir, "2026-01-01_00-00-00.000_keep_metadata.jsonl")
	if err := os.WriteFile(oldFile, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(oldFile, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	rec.StartCleanup(0, time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	if _, err := os.Stat(oldFile); err != nil {
		t.Fatalf("expected file to remain when retention is 0: %v", err)
	}
}
