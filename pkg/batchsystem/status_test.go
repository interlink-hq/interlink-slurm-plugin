package batchsystem

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadContainerExitCode(t *testing.T) {
	dir := t.TempDir()
	check := func(want int32, found bool, wantErr bool) {
		t.Helper()
		got, ok, err := ReadContainerExitCode(dir, "main")
		if got != want || ok != found || (err != nil) != wantErr {
			t.Fatalf("got (%d, %v, %v), want (%d, %v, error=%v)", got, ok, err, want, found, wantErr)
		}
	}
	check(0, false, false)
	if err := os.WriteFile(filepath.Join(dir, "init-main.status"), []byte(" 3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	check(3, true, false)
	if err := os.WriteFile(filepath.Join(dir, "run-main.status"), []byte("7\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	check(7, true, false)
	if err := os.WriteFile(filepath.Join(dir, "run-main.status"), []byte("invalid"), 0o600); err != nil {
		t.Fatal(err)
	}
	check(0, false, true)
}

func TestReadContainerExitCodeReadError(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "run-main.status"), 0o700); err != nil {
		t.Fatal(err)
	}

	if _, found, err := ReadContainerExitCode(dir, "main"); err == nil || found {
		t.Fatalf("got found=%v, err=%v; want read error", found, err)
	}
}

func TestReadContainerExitCodeRejectsInvalidInput(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"", ".", "..", "../other", "x/y", `x\y`} {
		if _, found, err := ReadContainerExitCode(dir, name); err == nil || found {
			t.Errorf("name %q: found=%v err=%v, want invalid name error", name, found, err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "run-main.status"), []byte("2147483648"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, found, err := ReadContainerExitCode(dir, "main"); err == nil || found {
		t.Errorf("out-of-range status: found=%v err=%v, want parse error", found, err)
	}
}
