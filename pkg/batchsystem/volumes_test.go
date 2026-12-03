package batchsystem

import (
	"os"
	"path/filepath"
	"testing"

	v1 "k8s.io/api/core/v1"
)

func TestRejectInvalidVolumePath(t *testing.T) {
	dir := t.TempDir()
	if err := writeVolumeFiles(dir, map[string][]byte{"key": []byte("secret")}, []v1.KeyToPath{{Key: "key", Path: "../escape"}}, 0644, false); err == nil {
		t.Fatal("volume traversal was accepted")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "escape")); !os.IsNotExist(err) {
		t.Fatalf("volume escaped its directory: %v", err)
	}
}
