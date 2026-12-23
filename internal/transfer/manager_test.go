package transfer

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestResumableUploadAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	data := make([]byte, 2*1024*1024+12345) // ~2.01 MiB
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}

	mgr1 := NewManager(func() string { return dir })
	initResp, err := mgr1.InitUpload(InitRequest{
		FileName:     "clip 2026:test.mp4",
		FileSize:     int64(len(data)),
		LastModified: 1700000000000,
		Fingerprint:  "fp-1",
		Source:       "test",
	})
	if err != nil {
		t.Fatalf("InitUpload: %v", err)
	}
	if initResp.Offset != 0 || initResp.Resumed {
		t.Fatalf("expected fresh upload offset=0, got %+v", initResp)
	}

	// Send first 1 MiB
	part1 := data[:1024*1024]
	got, err := mgr1.WriteChunk(initResp.UploadID, 0, bytes.NewReader(part1), int64(len(part1)))
	if err != nil || got != int64(len(part1)) {
		t.Fatalf("WriteChunk part1 failed: got=%d err=%v", got, err)
	}

	// Simulate server shutdown / Wi-Fi drop mid-transfer
	mgr1.CloseAll()

	// Start a brand-new manager pointing at same folder and init with same fingerprint -> MUST resume!
	mgr2 := NewManager(func() string { return dir })
	resumeResp, err := mgr2.InitUpload(InitRequest{
		FileName:     "clip 2026:test.mp4",
		FileSize:     int64(len(data)),
		LastModified: 1700000000000,
		Fingerprint:  "fp-1",
		Source:       "test",
	})
	if err != nil {
		t.Fatalf("Resume InitUpload: %v", err)
	}
	if !resumeResp.Resumed || resumeResp.Offset != int64(len(part1)) {
		t.Fatalf("expected resume at %d, got %+v", len(part1), resumeResp)
	}

	// Idempotent duplicate chunk retry (sending part1 again should succeed without corrupting)
	gotDup, err := mgr2.WriteChunk(resumeResp.UploadID, 0, bytes.NewReader(part1), int64(len(part1)))
	if err != nil || gotDup != int64(len(part1)) {
		t.Fatalf("duplicate chunk retry failed: got=%d err=%v", gotDup, err)
	}

	// Send remainder
	part2 := data[1024*1024:]
	got2, err := mgr2.WriteChunk(resumeResp.UploadID, resumeResp.Offset, bytes.NewReader(part2), int64(len(part2)))
	if err != nil || got2 != int64(len(data)) {
		t.Fatalf("WriteChunk part2 failed: got=%d err=%v", got2, err)
	}

	sum := sha256.Sum256(data)
	wantHash := hex.EncodeToString(sum[:])

	// Wrong checksum must be rejected and NOT complete
	if _, err := mgr2.CompleteUpload(resumeResp.UploadID, "0000000000000000000000000000000000000000000000000000000000000000"); !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("expected ErrChecksumMismatch, got %v", err)
	}

	view, err := mgr2.CompleteUpload(resumeResp.UploadID, wantHash)
	if err != nil {
		t.Fatalf("CompleteUpload: %v", err)
	}
	if !view.Verified || view.SHA256 != wantHash {
		t.Fatalf("expected verified sha256=%s, got verified=%v sha256=%s", wantHash, view.Verified, view.SHA256)
	}

	saved, err := os.ReadFile(view.FinalPath)
	if err != nil {
		t.Fatalf("ReadFile final: %v", err)
	}
	if !bytes.Equal(saved, data) {
		t.Fatalf("saved file content mismatch")
	}
	if filepath.Base(view.FinalPath) != "clip 2026_test.mp4" {
		t.Fatalf("expected sanitized name, got %s", view.FinalPath)
	}

	// Ensure duplicate upload does not overwrite existing file
	init2, err := mgr2.InitUpload(InitRequest{
		FileName:    "clip 2026:test.mp4",
		FileSize:    int64(len(data)),
		Fingerprint: "fp-2",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr2.WriteChunk(init2.UploadID, 0, bytes.NewReader(data), int64(len(data))); err != nil {
		t.Fatal(err)
	}
	view2, err := mgr2.CompleteUpload(init2.UploadID, "")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(view2.FinalPath) != "clip 2026_test (1).mp4" {
		t.Fatalf("expected unique duplicate name, got %s", view2.FinalPath)
	}
}

func TestParallelMultiStreamOutOfOrderAndResumeWithGap(t *testing.T) {
	dir := t.TempDir()
	// 5 MiB + odd tail, uploaded across 4 concurrent out-of-order streams with a simulated gap & restart
	totalSize := 5*1024*1024 + 777
	data := make([]byte, totalSize)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	wantHash := hex.EncodeToString(sum[:])

	mgr1 := NewManager(func() string { return dir })
	initResp, err := mgr1.InitUpload(InitRequest{
		FileName:    "parallel_big.mp4",
		FileSize:    int64(totalSize),
		Fingerprint: "fp-parallel-1",
		Parallel:    true,
		ChunkSize:   1 << 20,
	})
	if err != nil {
		t.Fatalf("InitUpload parallel: %v", err)
	}
	if !initResp.ParallelSupported || initResp.MaxStreams < 2 {
		t.Fatalf("expected parallel support, got %+v", initResp)
	}

	// Out-of-bounds offset must be rejected cleanly
	if _, err := mgr1.WriteChunkParallel(initResp.UploadID, int64(totalSize)+10, bytes.NewReader([]byte("x")), 1); !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("expected ErrInvalidRange for out-of-bounds write, got %v", err)
	}

	// Send chunks 0, 2, 4 concurrently (intentionally skipping chunk 1 & 3 to simulate network drop mid-parallel!)
	chunks := []struct{ start, end int }{
		{0, 1 << 20},
		{1 << 20, 2 << 20},
		{2 << 20, 3 << 20},
		{3 << 20, 4 << 20},
		{4 << 20, totalSize},
	}

	var wg sync.WaitGroup
	errs := make(chan error, 3)
	for _, idx := range []int{4, 0, 2} {
		c := chunks[idx]
		wg.Add(1)
		go func(start, end int) {
			defer wg.Done()
			_, err := mgr1.WriteChunkParallel(initResp.UploadID, int64(start), bytes.NewReader(data[start:end]), int64(end-start))
			if err != nil {
				errs <- err
			}
		}(c.start, c.end)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("parallel chunk failed: %v", err)
	}

	// Attempting CompleteUpload with gaps MUST fail with ErrIncompleteFile!
	if _, err := mgr1.CompleteUpload(initResp.UploadID, wantHash); !errors.Is(err, ErrIncompleteFile) {
		t.Fatalf("expected ErrIncompleteFile when gaps exist, got %v", err)
	}

	// Simulate app restart and resume!
	mgr1.CloseAll()
	mgr2 := NewManager(func() string { return dir })
	resumed, err := mgr2.InitUpload(InitRequest{
		FileName:    "parallel_big.mp4",
		FileSize:    int64(totalSize),
		Fingerprint: "fp-parallel-1",
		Parallel:    true,
	})
	if err != nil {
		t.Fatalf("Resume parallel InitUpload: %v", err)
	}
	if !resumed.Resumed || len(resumed.CompletedRanges) != 3 {
		t.Fatalf("expected 3 resumed completed ranges, got %+v", resumed)
	}

	// Upload missing chunks 1 & 3 concurrently (plus a duplicate of chunk 2 to test idempotency)
	errs2 := make(chan error, 3)
	for _, idx := range []int{3, 1, 2} {
		c := chunks[idx]
		wg.Add(1)
		go func(start, end int) {
			defer wg.Done()
			_, err := mgr2.WriteChunkParallel(resumed.UploadID, int64(start), bytes.NewReader(data[start:end]), int64(end-start))
			if err != nil {
				errs2 <- err
			}
		}(c.start, c.end)
	}
	wg.Wait()
	close(errs2)
	for err := range errs2 {
		t.Fatalf("parallel resume chunk failed: %v", err)
	}

	view, err := mgr2.CompleteUpload(resumed.UploadID, wantHash)
	if err != nil {
		t.Fatalf("CompleteUpload after parallel resume: %v", err)
	}
	if !view.Verified || view.SHA256 != wantHash || !view.Parallel {
		t.Fatalf("expected verified parallel upload, got %+v", view)
	}

	saved, err := os.ReadFile(view.FinalPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(saved, data) {
		t.Fatal("parallel assembled file content mismatch")
	}
}

func TestNestedSubDirAndSkipExisting(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(func() string { return dir })
	payload := []byte("hello nested folder file content")

	// Traversal segments like "../" must be stripped safely
	initResp, err := mgr.InitUpload(InitRequest{
		FileName:     "photo.jpg",
		FileSize:     int64(len(payload)),
		SubDir:       "../Album2026/Day1/Sub:Folder",
		SkipExisting: true,
	})
	if err != nil {
		t.Fatalf("InitUpload nested: %v", err)
	}
	if initResp.Skipped {
		t.Fatalf("should not skip before file exists")
	}
	if _, err := mgr.WriteChunk(initResp.UploadID, 0, bytes.NewReader(payload), int64(len(payload))); err != nil {
		t.Fatal(err)
	}
	view, err := mgr.CompleteUpload(initResp.UploadID, "")
	if err != nil {
		t.Fatal(err)
	}
	expectedPath := filepath.Join(dir, "Album2026", "Day1", "Sub_Folder", "photo.jpg")
	if view.FinalPath != expectedPath {
		t.Fatalf("expected %s, got %s", expectedPath, view.FinalPath)
	}

	// Re-upload same folder with SkipExisting=true -> must skip immediately!
	skipResp, err := mgr.InitUpload(InitRequest{
		FileName:     "photo.jpg",
		FileSize:     int64(len(payload)),
		SubDir:       "Album2026/Day1/Sub:Folder",
		SkipExisting: true,
	})
	if err != nil {
		t.Fatalf("InitUpload skip: %v", err)
	}
	if !skipResp.Skipped || skipResp.Offset != int64(len(payload)) {
		t.Fatalf("expected skipped=true offset=%d, got %+v", len(payload), skipResp)
	}
}

func TestAutoReopenStaleHandleDuringParallelWrite(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(func() string { return dir })
	data := make([]byte, 2*1024*1024)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	wantHash := hex.EncodeToString(sum[:])

	initResp, err := mgr.InitUpload(InitRequest{
		FileName: "usb_recover.mp4",
		FileSize: int64(len(data)),
		Parallel: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Write first half
	half := len(data) / 2
	if _, err := mgr.WriteChunkParallel(initResp.UploadID, 0, bytes.NewReader(data[:half]), int64(half)); err != nil {
		t.Fatal(err)
	}
	// Simulate USB exFAT handle invalidation by closing underlying *os.File
	mgr.mu.RLock()
	sess := mgr.sessions[initResp.UploadID]
	mgr.mu.RUnlock()
	sess.mu.Lock()
	_ = sess.file.Close()
	sess.mu.Unlock()

	// Next write fails on invalidated handle and drops s.file to nil
	if _, err := mgr.WriteChunkParallel(initResp.UploadID, int64(half), bytes.NewReader(data[half:]), int64(half)); err == nil {
		t.Fatal("expected error on closed file handle")
	}
	// Immediate client retry MUST auto-reopen part file and succeed!
	if _, err := mgr.WriteChunkParallel(initResp.UploadID, int64(half), bytes.NewReader(data[half:]), int64(half)); err != nil {
		t.Fatalf("expected auto-reopen retry to succeed, got: %v", err)
	}
	view, err := mgr.CompleteUpload(initResp.UploadID, wantHash)
	if err != nil || !view.Verified {
		t.Fatalf("expected verified complete after USB handle recovery, view=%+v err=%v", view, err)
	}
}

func TestUSBSafeSequentialStagingAvoidsExFATZeroFillAndHashesInline(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(func() string { return dir })
	// Force USB/exFAT Safe Mode even on NTFS temp dir
	mgr.isDiskSafeDir = func(string) bool { return true }

	totalSize := 4*1024*1024 + 333
	data := make([]byte, totalSize)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	wantHash := hex.EncodeToString(sum[:])

	initResp, err := mgr.InitUpload(InitRequest{
		FileName:  "external_hdd_video.mp4",
		FileSize:  int64(totalSize),
		Parallel:  true,
		ChunkSize: 16 << 20, // should be capped to 8 MiB in USB-safe mode
	})
	if err != nil {
		t.Fatalf("InitUpload usb-safe: %v", err)
	}
	if !initResp.DiskSafeMode || initResp.ChunkSize > usbSafeChunkCap || initResp.MaxStreams != usbSafeMaxStreams {
		t.Fatalf("expected DiskSafeMode=true chunk<=8MiB streams=%d, got %+v", usbSafeMaxStreams, initResp)
	}

	mgr.mu.RLock()
	sess := mgr.sessions[initResp.UploadID]
	mgr.mu.RUnlock()

	chunks := []struct{ start, end int }{
		{0, 1 << 20},
		{1 << 20, 2 << 20},
		{2 << 20, 3 << 20},
		{3 << 20, totalSize},
	}

	// Upload chunks 3, 2, 1 out-of-order BEFORE chunk 0!
	for _, idx := range []int{3, 2, 1} {
		c := chunks[idx]
		if _, err := mgr.WriteChunkParallel(initResp.UploadID, int64(c.start), bytes.NewReader(data[c.start:c.end]), int64(c.end-c.start)); err != nil {
			t.Fatalf("staged chunk %d failed: %v", idx, err)
		}
	}

	// CRITICAL PROOF: Because chunk 0 hasn't arrived yet, .part on disk MUST STILL BE 0 BYTES!
	// Zero out-of-order WriteAt -> zero exFAT zero-fill amplification -> zero HDD random seek!
	stBefore, err := os.Stat(sess.partPath)
	if err != nil {
		t.Fatal(err)
	}
	if stBefore.Size() != 0 {
		t.Fatalf("expected 0 bytes on disk before chunk 0 arrives (no exFAT zero-fill!), got %d bytes", stBefore.Size())
	}

	// Now send chunk 0 -> must sequentially flush chunks 0, 1, 2, 3 in order AND hash inline!
	c0 := chunks[0]
	if _, err := mgr.WriteChunkParallel(initResp.UploadID, 0, bytes.NewReader(data[c0.start:c0.end]), int64(c0.end-c0.start)); err != nil {
		t.Fatalf("chunk 0 failed: %v", err)
	}

	sess.mu.Lock()
	hashed := sess.hashedBytes
	stagedRem := sess.stagedBytes
	sess.mu.Unlock()
	if stagedRem != 0 {
		t.Fatalf("expected all staged RAM freed after sequential flush, remaining=%d", stagedRem)
	}
	if hashed != int64(totalSize) {
		t.Fatalf("expected inline sequential SHA-256 to cover all %d bytes without re-reading HDD, got %d", totalSize, hashed)
	}

	view, err := mgr.CompleteUpload(initResp.UploadID, wantHash)
	if err != nil {
		t.Fatalf("CompleteUpload usb-safe: %v", err)
	}
	if !view.Verified || !view.DiskSafeMode || view.SHA256 != wantHash {
		t.Fatalf("unexpected view: %+v", view)
	}
	saved, err := os.ReadFile(view.FinalPath)
	if err != nil || !bytes.Equal(saved, data) {
		t.Fatalf("assembled USB-safe file mismatch: err=%v", err)
	}
}
