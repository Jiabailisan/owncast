package settings

import (
	"os"
	"path/filepath"
	"testing"
)

func TestValidateFrontendDirRejectsAncestorOfDataDirectory(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "index.html"), []byte("<html></html>"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Chdir(root)

	if _, err := ValidateFrontendDir(root); err == nil {
		t.Fatalf("ValidateFrontendDir(%q) succeeded even though it is an ancestor of private data dir %q", root, dataDir)
	}
}
