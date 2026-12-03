package batchsystem

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"al.essio.dev/pkg/shellescape"
)

func runPodScript(t *testing.T, dir, body string, wantExit int) {
	t.Helper()
	script := BashContainerFunctions + "\nworkingPath=" + shellescape.Quote(dir) + "\n" + body + BashContainerWait
	cmd := exec.Command("bash", "-c", script)
	cmd.Dir = dir
	output, err := cmd.CombinedOutput()
	if wantExit == 0 {
		if err != nil {
			t.Fatalf("script failed: %v\n%s", err, output)
		}
		return
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != wantExit {
		t.Fatalf("script error = %v, want exit %d\n%s", err, wantExit, output)
	}
}

func requireFile(t *testing.T, dir, name, want string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != want {
		t.Errorf("%s = %q, want %q", name, data, want)
	}
}

func requireLogPrefix(t *testing.T, dir, name, want string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(data), want) {
		t.Errorf("%s = %q, want prefix %q", name, data, want)
	}
}

func TestBashContainerScript(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	dir := t.TempDir()
	literal := `a 'b' $HOME $(touch pwned) ;`
	body := BashContainerCommand("setup", true, []string{"printf", "'%s\\n'"}, []string{"setup"}, nil) + "\n" +
		BashContainerCommand("main", false, []string{"printf", "'%s\\n'"}, []string{literal}, []string{"", "two words"}) + "\n" +
		BashContainerCommand("failure", false, []string{"bash", "-c"}, []string{"exit 7"}, nil) + "\n"
	runPodScript(t, dir, body, 7)
	requireFile(t, dir, "init-setup.status", "0\n")
	requireLogPrefix(t, dir, "init-setup.out", "setup\n")
	requireFile(t, dir, "run-main.status", "0\n")
	requireLogPrefix(t, dir, "run-main.out", literal+"\n\ntwo words\n")
	requireFile(t, dir, "run-failure.status", "7\n")
	if _, err := os.Stat(filepath.Join(dir, "pwned")); !os.IsNotExist(err) {
		t.Fatalf("argument was executed or stat failed: %v", err)
	}
}

func TestBashContainerScriptInitFailure(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	dir := t.TempDir()
	body := strings.Join([]string{
		BashContainerCommand("setup", true, []string{"bash", "-c"}, []string{"exit 3"}, nil),
		BashContainerCommand("main", false, []string{"touch", "started"}, nil, nil),
	}, "\n")
	runPodScript(t, dir, body, 3)
	requireFile(t, dir, "init-setup.status", "3\n")
	if _, err := os.Stat(filepath.Join(dir, "started")); !os.IsNotExist(err) {
		t.Fatalf("application started after init failure or stat failed: %v", err)
	}
}
