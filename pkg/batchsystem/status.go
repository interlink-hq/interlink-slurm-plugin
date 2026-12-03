package batchsystem

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ReadContainerExitCode reads the status files written by BashContainerFunctions.
// It returns found=false without writing a file when neither status exists.
// Application status takes precedence over init status. Container names must be
// a single non-empty path component.
func ReadContainerExitCode(path, containerName string) (int32, bool, error) {
	if containerName == "" || containerName == "." || containerName == ".." ||
		containerName != filepath.Base(containerName) || strings.ContainsAny(containerName, `/\`) {
		return 0, false, fmt.Errorf("invalid container name %q", containerName)
	}
	name := filepath.Base(containerName)
	for _, p := range []string{filepath.Join(path, "run-"+name+".status"), filepath.Join(path, "init-"+name+".status")} {
		raw, err := os.ReadFile(p)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return 0, false, err
		}
		code, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 32)
		if err != nil {
			return 0, false, fmt.Errorf("parse %s: %w", p, err)
		}
		return int32(code), true, nil
	}
	return 0, false, nil
}
