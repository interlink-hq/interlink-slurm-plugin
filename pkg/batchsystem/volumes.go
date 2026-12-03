package batchsystem

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	commonIL "github.com/interlink-hq/interlink/pkg/interlink"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

func writeVolumeFiles(dir string, files map[string][]byte, items []v1.KeyToPath, mode int32, optional bool) error {
	selected := make(map[string][]byte)
	modes := make(map[string]int32)
	if len(items) == 0 {
		selected = files
	} else {
		for _, item := range items {
			value, ok := files[item.Key]
			if !ok {
				if optional {
					continue
				}
				return fmt.Errorf("volume key %q not found", item.Key)
			}
			if _, exists := selected[item.Path]; exists {
				return fmt.Errorf("duplicate volume path %q", item.Path)
			}
			selected[item.Path] = value
			if item.Mode != nil {
				modes[item.Path] = *item.Mode
			}
		}
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	for path, content := range selected {
		if !filepath.IsLocal(path) || strings.HasPrefix(path, "..") || filepath.Clean(path) != path {
			return fmt.Errorf("invalid volume path %q", path)
		}
		target := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			return err
		}
		fileMode := mode
		if m, ok := modes[path]; ok {
			fileMode = m
		}
		permissions := os.FileMode(0600)
		if fileMode&0111 != 0 {
			permissions |= 0100
		}
		if err := os.WriteFile(target, content, permissions); err != nil {
			return err
		}
	}
	return nil
}

func configMapFiles(cm v1.ConfigMap) (map[string][]byte, error) {
	files := make(map[string][]byte)
	for k, v := range cm.Data {
		files[k] = []byte(v)
	}
	for k, v := range cm.BinaryData {
		if _, exists := files[k]; exists {
			return nil, fmt.Errorf("duplicate ConfigMap key %s", k)
		}
		files[k] = v
	}
	return files, nil
}

func prepareMounts(data commonIL.RetrievedPodData, c v1.Container, dir string) ([]string, error) {
	var mounts []string
	for _, mount := range c.VolumeMounts {
		if len(validation.IsDNS1123Label(mount.Name)) != 0 || !filepath.IsAbs(mount.MountPath) ||
			filepath.Clean(mount.MountPath) != mount.MountPath || strings.ContainsAny(mount.MountPath, ":,\x00\r\n") ||
			mount.SubPath != "" || mount.SubPathExpr != "" || mount.MountPropagation != nil || mount.RecursiveReadOnly != nil {
			return nil, fmt.Errorf("unsupported or invalid mount %q", mount.Name)
		}
		var volume *v1.Volume
		for i := range data.Pod.Spec.Volumes {
			if data.Pod.Spec.Volumes[i].Name == mount.Name {
				volume = &data.Pod.Spec.Volumes[i]
				break
			}
		}
		if volume == nil {
			return nil, fmt.Errorf("volume %s not found", mount.Name)
		}
		path := filepath.Join(dir, "volumes", c.Name, mount.Name)
		readonly := mount.ReadOnly
		if volume.EmptyDir != nil {
			if volume.EmptyDir.Medium != "" || volume.EmptyDir.SizeLimit != nil {
				return nil, fmt.Errorf("emptyDir medium and size limits are not supported")
			}
			path = filepath.Join(dir, "volumes", "shared", mount.Name)
			if err := os.MkdirAll(path, 0700); err != nil {
				return nil, err
			}
		} else {
			var retrieved *commonIL.RetrievedContainer
			for i := range data.Containers {
				if data.Containers[i].Name == c.Name {
					retrieved = &data.Containers[i]
					break
				}
			}
			if retrieved == nil {
				return nil, fmt.Errorf("retrieved data missing for container %s", c.Name)
			}
			files := make(map[string][]byte)
			var items []v1.KeyToPath
			var mode int32 = 0644
			var optional, found bool
			switch {
			case volume.ConfigMap != nil:
				source := volume.ConfigMap
				optional = source.Optional != nil && *source.Optional
				items = source.Items
				if source.DefaultMode != nil {
					mode = *source.DefaultMode
				}
				for _, cm := range retrieved.ConfigMaps {
					if cm.Name == source.Name {
						var err error
						files, err = configMapFiles(cm)
						if err != nil {
							return nil, err
						}
						found = true
						break
					}
				}
			case volume.Secret != nil:
				source := volume.Secret
				optional = source.Optional != nil && *source.Optional
				items = source.Items
				if source.DefaultMode != nil {
					mode = *source.DefaultMode
				}
				for _, secret := range retrieved.Secrets {
					if secret.Name == source.SecretName {
						files, found = secret.Data, true
						break
					}
				}
			case volume.Projected != nil:
				if volume.Projected.DefaultMode != nil {
					mode = *volume.Projected.DefaultMode
				}
				for _, source := range volume.Projected.Sources {
					switch {
					case source.ConfigMap != nil:
						for _, item := range source.ConfigMap.Items {
							if item.Mode != nil {
								return nil, fmt.Errorf("projected volume per-item modes are not supported")
							}
						}
					case source.DownwardAPI != nil:
						for _, item := range source.DownwardAPI.Items {
							if item.Mode != nil {
								return nil, fmt.Errorf("projected volume per-item modes are not supported")
							}
						}
					case source.ServiceAccountToken != nil:
					default:
						return nil, fmt.Errorf("unsupported projected volume source")
					}
				}
				for _, cm := range retrieved.ProjectedVolumeMaps {
					if cm.Name == volume.Name {
						var err error
						files, err = configMapFiles(cm)
						if err != nil {
							return nil, err
						}
						found = true
						break
					}
				}
				if found {
					for _, source := range volume.Projected.Sources {
						var required []string
						if source.ServiceAccountToken != nil {
							required = append(required, source.ServiceAccountToken.Path)
						}
						if source.DownwardAPI != nil {
							for _, item := range source.DownwardAPI.Items {
								required = append(required, item.Path)
							}
						}
						if source.ConfigMap != nil && (source.ConfigMap.Optional == nil || !*source.ConfigMap.Optional) {
							for _, item := range source.ConfigMap.Items {
								required = append(required, item.Path)
							}
						}
						for _, path := range required {
							if _, ok := files[path]; !ok {
								return nil, fmt.Errorf("projected volume %s is missing %q", volume.Name, path)
							}
						}
					}
				}
			default:
				return nil, fmt.Errorf("volume type %s is not supported", volume.Name)
			}
			if !found && !optional {
				return nil, fmt.Errorf("data for volume %s not found", volume.Name)
			}
			if err := writeVolumeFiles(path, files, items, mode, optional); err != nil {
				return nil, err
			}
			readonly = true
		}
		bind := path + ":" + mount.MountPath
		if readonly {
			bind += ":ro"
		}
		mounts = append(mounts, bind)
	}
	return mounts, nil
}
