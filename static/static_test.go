package static

import (
	"errors"
	"io/fs"
	"testing"
)

func TestStaticFilesIncludeNextExport(t *testing.T) {
	if StaticFS == nil {
		t.Fatal("StaticFS is nil")
	}
	if _, err := fs.Stat(StaticFS, "index.html"); errors.Is(err, fs.ErrNotExist) {
		t.Skip("frontend export is not included in this Go test environment")
	} else if err != nil {
		t.Fatalf("index.html: %v", err)
	}

	hasNextAsset := false
	err := fs.WalkDir(StaticFS, "_next", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.IsDir() {
			hasNextAsset = true
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk _next: %v", err)
	}
	if !hasNextAsset {
		t.Fatal("embedded static output has no _next assets")
	}
}
