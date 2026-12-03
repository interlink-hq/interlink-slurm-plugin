package batchsystem

import (
	"fmt"

	commonIL "github.com/interlink-hq/interlink/pkg/interlink"
	v1 "k8s.io/api/core/v1"
)

// EnvironmentEntry is a literal container environment variable. Source and Key
// identify envFrom values for diagnostics; both are empty for explicit env.
type EnvironmentEntry struct {
	Name, Value string
	Source, Key string
}

// VisitContainerEnvironment visits envFrom entries in source order, followed by
// explicit env entries, preserving Kubernetes override precedence. Optional
// missing sources and an absent retrieved container are reported to warn when
// provided. The visitor is called in order and its first error is returned.
// As in the sidecar's existing contract, EnvVar.ValueFrom must already have been
// resolved into Value upstream.
func VisitContainerEnvironment(data *commonIL.RetrievedPodData, container v1.Container, warn func(error), visit func(EnvironmentEntry) error) error {
	var retrieved *commonIL.RetrievedContainer
	for i := range data.Containers {
		if data.Containers[i].Name == container.Name {
			retrieved = &data.Containers[i]
			break
		}
	}
	if retrieved == nil {
		if warn != nil {
			warn(fmt.Errorf("could not find retrieved container for %s in pod %s", container.Name, data.Pod.Name))
		}
	} else {
		for _, source := range container.EnvFrom {
			if source.SecretRef != nil {
				ref := source.SecretRef
				var secret *v1.Secret
				for i := range retrieved.Secrets {
					if retrieved.Secrets[i].Name == ref.Name {
						secret = &retrieved.Secrets[i]
						break
					}
				}
				if secret == nil {
					err := fmt.Errorf("could not find secret %s in container %s in pod %s", ref.Name, container.Name, data.Pod.Name)
					if ref.Optional != nil && *ref.Optional {
						if warn != nil {
							warn(err)
						}
						continue
					} else {
						return err
					}
				} else {
					for key, value := range secret.Data {
						if err := visit(EnvironmentEntry{source.Prefix + key, string(value), ref.Name, key}); err != nil {
							return err
						}
					}
				}
			}
			if source.ConfigMapRef != nil {
				ref := source.ConfigMapRef
				var configMap *v1.ConfigMap
				for i := range retrieved.ConfigMaps {
					if retrieved.ConfigMaps[i].Name == ref.Name {
						configMap = &retrieved.ConfigMaps[i]
						break
					}
				}
				if configMap == nil {
					err := fmt.Errorf("could not find configMap %s in container %s in pod %s", ref.Name, container.Name, data.Pod.Name)
					if ref.Optional != nil && *ref.Optional {
						if warn != nil {
							warn(err)
						}
						continue
					} else {
						return err
					}
				} else {
					for key, value := range configMap.Data {
						if err := visit(EnvironmentEntry{source.Prefix + key, value, ref.Name, key}); err != nil {
							return err
						}
					}
				}
			}
		}
	}
	for _, env := range container.Env {
		if err := visit(EnvironmentEntry{Name: env.Name, Value: env.Value}); err != nil {
			return err
		}
	}
	return nil
}
