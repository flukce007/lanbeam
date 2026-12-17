package outbox

import "testing"

func TestDeleteFilterCheck(t *testing.T) {
	f := DeleteFilter{
		ExcludeExtensions: []string{"jpg", "png"},
		ExcludeKeywords:   []string{"keep", "final"},
		MinSizeMB:         100,
	}

	if ok, _ := f.Check("clip.mp4", 200<<20, true); ok {
		t.Fatal("keepProtected item must not be deleted")
	}
	if ok, _ := f.Check("photo.JPG", 200<<20, false); ok {
		t.Fatal("excluded extension .jpg must not be deleted")
	}
	if ok, _ := f.Check("project_FINAL_cut.mp4", 200<<20, false); ok {
		t.Fatal("excluded keyword 'final' must not be deleted")
	}
	if ok, _ := f.Check("small.mp4", 50<<20, false); ok {
		t.Fatal("file smaller than MinSizeMB must not be deleted")
	}
	if ok, reason := f.Check("raw_gameplay.mp4", 500<<20, false); !ok {
		t.Fatalf("eligible video should be allowed to delete, got blocked: %s", reason)
	}

	f2 := DeleteFilter{
		IncludeExtensions: []string{"mp4", "mov"},
	}
	if ok, _ := f2.Check("notes.pdf", 500<<20, false); ok {
		t.Fatal("extension outside includeExtensions must not be deleted")
	}
	if ok, reason := f2.Check("video.mov", 10<<20, false); !ok {
		t.Fatalf("included extension .mov should be allowed, got: %s", reason)
	}
}
