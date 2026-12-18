package review

import (
	"os"
	"testing"
)

func TestSelectedMatching(t *testing.T) {
	if !Selected("a/b.go", nil) {
		t.Fatal("empty selection should match everything")
	}
	if !Selected("dir/sub/file.go", []string{"dir/sub"}) {
		t.Fatal("directory prefix should match descendant")
	}
	if Selected("dir/sub2/file.go", []string{"dir/sub"}) {
		t.Fatal("directory prefix must not match sibling prefix")
	}
}

func TestOwnDirectoryAndCleanAbandoned(t *testing.T) {
	dir, err := os.MkdirTemp("", "ccdp-review-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	owner, err := OwnDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	CleanAbandoned()
	if _, err = os.Stat(dir); err != nil {
		t.Fatalf("CleanAbandoned removed active directory: %v", err)
	}
	owner.Close()
	CleanAbandoned()
	if _, err = os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("CleanAbandoned did not reclaim released directory: %v", err)
	}
}
