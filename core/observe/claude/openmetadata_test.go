package claude

import (
	"os"
	"path/filepath"
	"testing"
)

// OpenMetadata is exported API from v0.10.3: it keeps its signature and opens the file.
func TestOpenMetadata_StillOpensTheFile(t *testing.T) {
	var open func(string) (*os.File, error) = OpenMetadata
	path := filepath.Join(t.TempDir(), "session-metadata.json")
	if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := open(path)
	if err != nil {
		t.Fatalf("OpenMetadata: %v", err)
	}
	_ = f.Close()
}
