package gosecbuild

import "testing"

func TestMissingLoaderIsRejected(t *testing.T) {
	t.Parallel()
	if _, err := loadByDirectory("package gosec"); err == nil {
		t.Fatal("accepted source without the pinned loader")
	}
}
