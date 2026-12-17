package transfer

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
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
