package slurm

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// createFile truncates or creates a file as os.Create does, with the same mode,
// but the handle only writes.
func TestCreateFileWriteOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "job.sh")
	if err := os.WriteFile(path, []byte("an older, longer script\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := createFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("new\n"); err != nil {
		t.Fatal(err)
	}
	// At the end of the file a read-write handle also fails to read (io.EOF): read
	// from the start, where it would read "new".
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Read(make([]byte, 1)); !errors.Is(err, syscall.EBADF) {
		t.Errorf("read: %v, want EBADF: the handle must not read", err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "new\n" {
		t.Errorf("content %q, %v, want the old one replaced", b, err)
	}

	created, err := createFile(filepath.Join(dir, "created"))
	if err != nil {
		t.Fatal(err)
	}
	if err := created.Close(); err != nil {
		t.Fatal(err)
	}
	reference, err := os.Create(filepath.Join(dir, "reference"))
	if err != nil {
		t.Fatal(err)
	}
	if err := reference.Close(); err != nil {
		t.Fatal(err)
	}
	got, errGot := os.Stat(filepath.Join(dir, "created"))
	want, errWant := os.Stat(filepath.Join(dir, "reference"))
	if errGot != nil || errWant != nil || got.Mode() != want.Mode() {
		t.Errorf("mode %v (%v), want os.Create's %v (%v)", got, errGot, want, errWant)
	}
}

// produceSLURMScript closes job.slurm and job.sh before sbatch can read them and
// returns a failed Close: with rclone's --vfs-cache-mode minimal, Close of a
// write-only file waits for the upload and returns its error.
func TestProduceSLURMScriptReturnsFailedClose(t *testing.T) {
	errUpload := errors.New("upload failed")
	for _, name := range []string{"job.slurm", "job.sh"} {
		t.Run(name, func(t *testing.T) {
			saved := closeJobFile
			t.Cleanup(func() { closeJobFile = saved })
			closeJobFile = func(f *os.File) error {
				err := f.Close()
				if filepath.Base(f.Name()) == name {
					return errUpload
				}
				return err
			}
			pod := v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: testNamespace, UID: "uid-close"}}
			commands := []ContainerCommand{{containerName: testContainer, containerCommand: []string{"sleep", "1"}, containerImage: "docker://busybox"}}
			_, err := produceSLURMScript(context.Background(), SlurmConfig{BashPath: testBashPath}, pod, t.TempDir(), pod.ObjectMeta, commands, ResourceLimits{CPU: 1, Memory: 1024 * 1024}, false, false, nil)
			if !errors.Is(err, errUpload) {
				t.Fatalf("produceSLURMScript() error %v, want the failed Close of %s", err, name)
			}
		})
	}
}
