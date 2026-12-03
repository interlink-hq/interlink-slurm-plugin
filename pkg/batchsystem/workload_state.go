package batchsystem

import (
	"fmt"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

type WorkloadState struct {
	Started  bool
	ExitCode *int32
}

// ParseWorkloadState interprets the append-only state file written by wrappers.
func ParseWorkloadState(data []byte) (map[string]WorkloadState, error) {
	result := make(map[string]WorkloadState)
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		parts := strings.Fields(line)
		if len(parts) < 2 || len(validation.IsDNS1123Label(parts[1])) != 0 {
			return nil, fmt.Errorf("invalid container state %q", line)
		}
		state := result[parts[1]]
		switch {
		case parts[0] == "start" && len(parts) == 2:
			state.Started = true
		case parts[0] == "exit" && len(parts) == 3:
			code, err := strconv.ParseInt(parts[2], 10, 32)
			if err != nil || code < 0 || code > 255 {
				return nil, fmt.Errorf("invalid container exit state %q", line)
			}
			value := int32(code)
			state.Started, state.ExitCode = true, &value
		default:
			return nil, fmt.Errorf("invalid container state %q", line)
		}
		result[parts[1]] = state
	}
	return result, nil
}
