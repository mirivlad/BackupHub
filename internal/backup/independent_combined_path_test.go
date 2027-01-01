package backup

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestIndependent119Then73LogicalProgressPath(t *testing.T) {
	logical := "deep/" + strings.Repeat("я", 127) + ".pdf"
	physical, err := encodeLogicalRel(nameEncodingLongV1, logical)
	if err != nil {
		t.Fatal(err)
	}
	root := "/tmp/staging"
	if got := safeResticPath(root, filepath.Join(root, physical), nameEncodingLongV1); got != logical {
		t.Fatalf("got %q want %q", got, logical)
	}
}
