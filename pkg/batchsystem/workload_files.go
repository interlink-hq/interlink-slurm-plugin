package batchsystem

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

var safeWorkloadRoot = regexp.MustCompile(`^/[A-Za-z0-9_./-]+$`)
var safeWorkloadUID = regexp.MustCompile(`^[A-Za-z0-9-]+$`)

func ValidateWorkloadRoot(root string) error {
	if !filepath.IsAbs(root) || !safeWorkloadRoot.MatchString(root) ||
		filepath.Clean(root) != strings.TrimSuffix(root, "/") || root == "/" {
		return fmt.Errorf("DataRootFolder must be a clean non-root absolute path without whitespace or shell metacharacters")
	}
	return nil
}

func InitializeWorkloadRoot(root string) error {
	if err := ValidateWorkloadRoot(root); err != nil {
		return err
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	info, err := os.Stat(root)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("DataRootFolder must be a private directory (mode 0700)")
	}
	return nil
}

func WorkloadDirectory(root, namespace, uid string) (string, error) {
	if len(validation.IsDNS1123Label(namespace)) != 0 || len(uid) > 128 || !safeWorkloadUID.MatchString(uid) {
		return "", fmt.Errorf("invalid pod namespace or UID")
	}
	return filepath.Join(root, namespace, uid), nil
}

// TailOffset finds the start of the last lines without reading the whole file.
func TailOffset(file *os.File, lines int) (int64, error) {
	info, err := file.Stat()
	if err != nil {
		return 0, err
	}
	end := info.Size()
	pos := end
	buf := make([]byte, 4096)
	for pos > 0 {
		n := int64(len(buf))
		if pos < n {
			n = pos
		}
		pos -= n
		if _, err := file.ReadAt(buf[:n], pos); err != nil {
			return 0, err
		}
		for i := n - 1; i >= 0; i-- {
			if buf[i] == '\n' && pos+i != end-1 {
				lines--
				if lines == 0 {
					return pos + i + 1, nil
				}
			}
		}
	}
	return 0, nil
}
