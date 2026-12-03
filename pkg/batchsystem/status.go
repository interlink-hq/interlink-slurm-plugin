package batchsystem

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// ReadContainerExitCode reads the status files written by BashContainerFunctions.
// It returns found=false without writing a file when neither status exists.
// Application status takes precedence over init status. Callers must validate
// the container name before using it as part of a path.
func ReadContainerExitCode(path, containerName string) (int32, bool, error) {
	for _, p := range []string{path + "/run-" + containerName + ".status", path + "/init-" + containerName + ".status"} {
		raw, err := os.ReadFile(p)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return 0, false, err
		}
		code, err := strconv.Atoi(strings.TrimSpace(string(raw)))
		if err != nil {
			return 0, false, fmt.Errorf("parse %s: %w", p, err)
		}
		return int32(code), true, nil
	}
	return 0, false, nil
}
