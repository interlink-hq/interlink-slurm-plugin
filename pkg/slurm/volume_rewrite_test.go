package slurm

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/trace"
	v1 "k8s.io/api/core/v1"
)

const (
	keptFile     = "keep"
	caCertFile   = "ca.crt"
	saMountPoint = "/var/run/secrets/kubernetes.io/serviceaccount"
	saVolume     = "kube-api-access"
)

// removeStaleFiles keeps what is about to be written, the first element of a
// nested key included, and removes the rest; a folder not written yet is fine.
func TestRemoveStaleFiles(t *testing.T) {
	dir := t.TempDir()
	for _, p := range []string{keptFile, "stale", "sub/file", "sub/stale", "old/file"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, p), []byte(p), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := removeStaleFiles(dir, map[string][]byte{keptFile: nil, "sub/file": nil, "new": nil}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	if len(got) != 2 || got[0] != keptFile || got[1] != "sub" {
		t.Errorf("left %v, want [keep sub]", got)
	}
	if sub, err := os.ReadDir(filepath.Join(dir, "sub")); err != nil || len(sub) != 1 || sub[0].Name() != "file" {
		t.Errorf("left %v in sub, %v; want [file]", sub, err)
	}
	if err := removeStaleFiles(filepath.Join(dir, "missing"), nil); err != nil {
		t.Errorf("a missing folder: %v", err)
	}
}

// A volume folder that a second container of the pod writes again keeps a file
// both write the same, not removed and written again; a file only the first
// wrote goes away, and the new one appears.
func TestMountDataSimpleVolumeSharedByContainers(t *testing.T) {
	t.Setenv("SHARED_FS", "true")
	dir := t.TempDir()
	mount := v1.VolumeMount{Name: saVolume, MountPath: saMountPoint}
	span := trace.SpanFromContext(context.Background())
	write := func(files map[string][]byte) {
		t.Helper()
		if _, _, err := mountDataSimpleVolume(context.Background(), singularityRuntime, &v1.Container{Name: testContainer}, dir, span, mount, files, 0, "projectedVolumeMaps", 0o644); err != nil {
			t.Fatal(err)
		}
	}
	folder := filepath.Join(dir, "projectedVolumeMaps", mount.Name)

	const ca = "one"
	write(map[string][]byte{caCertFile: []byte(ca), "namespace": []byte("ns")})
	// Held open, the first ca.crt cannot give its inode to a new file.
	held, err := os.Open(filepath.Join(folder, caCertFile))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	before, err := held.Stat()
	if err != nil {
		t.Fatal(err)
	}

	write(map[string][]byte{caCertFile: []byte(ca), "token": []byte("t")})
	after, err := os.Stat(filepath.Join(folder, caCertFile))
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Error("ca.crt, the same for both containers, was removed and written again")
	}
	for name, want := range map[string]string{caCertFile: ca, "token": "t"} {
		if b, err := os.ReadFile(filepath.Join(folder, name)); err != nil || string(b) != want {
			t.Errorf("%s: %q, %v, want %q", name, b, err, want)
		}
	}
	if _, err := os.Stat(filepath.Join(folder, "namespace")); !os.IsNotExist(err) {
		t.Errorf("namespace, written only by the first container, is still there: %v", err)
	}
}

// A volume with a read-only mode is written again by a second container, and
// with new content, as by a create sent again after its Secret changed: the
// plugin, not root, cannot open such a file for writing.
func TestMountDataSimpleVolumeReadOnlyMode(t *testing.T) {
	t.Setenv("SHARED_FS", "true")
	dir := t.TempDir()
	mount := v1.VolumeMount{Name: saVolume, MountPath: saMountPoint}
	span := trace.SpanFromContext(context.Background())
	file := filepath.Join(dir, "secrets", mount.Name, caCertFile)
	for _, content := range []string{"one", "one", "two"} {
		binds, _, err := mountDataSimpleVolume(context.Background(), singularityRuntime, &v1.Container{Name: testContainer}, dir, span, mount, map[string][]byte{caCertFile: []byte(content)}, 0, "secrets", 0o400)
		if err != nil || len(binds) == 0 {
			t.Fatalf("writing %q: binds %v, %v", content, binds, err)
		}
		fi, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(file); err != nil || string(b) != content || fi.Mode().Perm() != 0o400 {
			t.Fatalf("after writing %q: %q, %v, mode %v", content, b, err, fi.Mode().Perm())
		}
	}
}

// An item path with a folder (dir/file), valid in projected and downwardAPI
// volumes, is written with its folder; it used to fail and drop the volume.
func TestMountDataSimpleVolumeNestedPath(t *testing.T) {
	t.Setenv("SHARED_FS", "true")
	dir := t.TempDir()
	mount := v1.VolumeMount{Name: saVolume, MountPath: saMountPoint}
	span := trace.SpanFromContext(context.Background())
	key := "sub/" + caCertFile
	binds, _, err := mountDataSimpleVolume(context.Background(), singularityRuntime, &v1.Container{Name: testContainer}, dir, span, mount, map[string][]byte{key: []byte("nested")}, 0, "projectedVolumeMaps", 0o644)
	if err != nil || len(binds) != 1 {
		t.Fatalf("binds %v, %v", binds, err)
	}
	file := filepath.Join(dir, "projectedVolumeMaps", mount.Name, key)
	if b, err := os.ReadFile(file); err != nil || string(b) != "nested" {
		t.Fatalf("%s = %q, %v", file, b, err)
	}
	if want := file + ":" + filepath.Join(saMountPoint, key) + ":rw "; binds[0] != want {
		t.Errorf("bind %q, want %q", binds[0], want)
	}
}

// A file of a volume that cannot be written fails the mount; it used to drop
// the volume.
func TestMountDataSimpleVolumeFailedWrite(t *testing.T) {
	t.Setenv("SHARED_FS", "true")
	mount := v1.VolumeMount{Name: saVolume, MountPath: saMountPoint}
	span := trace.SpanFromContext(context.Background())
	tooLong := strings.Repeat("x", 300) // over NAME_MAX, also for root
	binds, _, err := mountDataSimpleVolume(context.Background(), singularityRuntime, &v1.Container{Name: testContainer}, t.TempDir(), span, mount, map[string][]byte{tooLong: []byte("nested")}, 0, "projectedVolumeMaps", 0o644)
	if err == nil {
		t.Fatalf("binds %v and no error, want the failed write", binds)
	}
}
