package batchsystem

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"

	"al.essio.dev/pkg/shellescape"
	commonIL "github.com/interlink-hq/interlink/pkg/interlink"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

var envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ValidateWorkload rejects Kubernetes features the common script cannot honor.
func ValidateWorkload(data commonIL.RetrievedPodData) error {
	pod := data.Pod
	if pod.Name == "" || len(pod.Spec.Containers) == 0 {
		return fmt.Errorf("pod name and at least one container are required")
	}
	if data.JobScript != "" {
		return fmt.Errorf("custom job scripts are not supported")
	}
	if pod.Spec.SecurityContext != nil && !reflect.DeepEqual(*pod.Spec.SecurityContext, v1.PodSecurityContext{}) {
		return fmt.Errorf("pod security context is not supported")
	}
	if pod.Spec.HostPID || pod.Spec.HostIPC || (pod.Spec.ShareProcessNamespace != nil && *pod.Spec.ShareProcessNamespace) {
		return fmt.Errorf("host and shared pod namespaces are not supported")
	}
	names := make(map[string]bool)
	for _, c := range append(append([]v1.Container{}, pod.Spec.InitContainers...), pod.Spec.Containers...) {
		if len(validation.IsDNS1123Label(c.Name)) != 0 || c.Image == "" {
			return fmt.Errorf("invalid container name or image")
		}
		if names[c.Name] {
			return fmt.Errorf("duplicate container name %s", c.Name)
		}
		names[c.Name] = true
		if c.LivenessProbe != nil || c.ReadinessProbe != nil || c.StartupProbe != nil ||
			c.Lifecycle != nil || (c.SecurityContext != nil && !reflect.DeepEqual(*c.SecurityContext, v1.SecurityContext{})) ||
			c.WorkingDir != "" || len(c.Ports) != 0 || len(c.VolumeDevices) != 0 {
			return fmt.Errorf("container %s uses unsupported probes, lifecycle, security context, working directory, ports or volume devices", c.Name)
		}
		for _, e := range c.Env {
			if e.ValueFrom != nil {
				return fmt.Errorf("container %s uses unresolved environment variable %s", c.Name, e.Name)
			}
		}
		if len(c.EnvFrom) > 0 {
			found := false
			for _, retrieved := range data.Containers {
				if retrieved.Name == c.Name {
					found = true
					break
				}
			}
			if !found {
				return fmt.Errorf("retrieved environment data missing for container %s", c.Name)
			}
		}
	}
	return nil
}

type WorkloadResources struct{ CPUMilli, Memory, GPU int64 }

func containerResources(c v1.Container) (WorkloadResources, error) {
	r := WorkloadResources{CPUMilli: 1000, Memory: 128 * 1024 * 1024}
	for name := range c.Resources.Limits {
		if name != v1.ResourceCPU && name != v1.ResourceMemory && name != "nvidia.com/gpu" {
			return r, fmt.Errorf("container %s requests unsupported resource %s", c.Name, name)
		}
	}
	for name := range c.Resources.Requests {
		if name != v1.ResourceCPU && name != v1.ResourceMemory && name != "nvidia.com/gpu" {
			return r, fmt.Errorf("container %s requests unsupported resource %s", c.Name, name)
		}
	}
	quantity := func(name v1.ResourceName) int64 {
		q, found := c.Resources.Limits[name]
		if !found {
			q = c.Resources.Requests[name]
		}
		if name == v1.ResourceCPU {
			return q.MilliValue()
		}
		return q.Value()
	}
	if n := quantity(v1.ResourceCPU); n != 0 {
		r.CPUMilli = n
	}
	if n := quantity(v1.ResourceMemory); n != 0 {
		r.Memory = n
	}
	r.GPU = quantity("nvidia.com/gpu")
	if r.CPUMilli <= 0 || r.Memory <= 0 || r.GPU < 0 {
		return r, fmt.Errorf("invalid resources for container %s", c.Name)
	}
	return r, nil
}

func PodResources(pod v1.Pod) (WorkloadResources, error) {
	var app, init WorkloadResources
	for _, c := range pod.Spec.Containers {
		r, err := containerResources(c)
		if err != nil {
			return app, err
		}
		if app.CPUMilli > math.MaxInt64-r.CPUMilli || app.Memory > math.MaxInt64-r.Memory || app.GPU > math.MaxInt64-r.GPU {
			return app, fmt.Errorf("pod resource request overflows")
		}
		app.CPUMilli += r.CPUMilli
		app.Memory += r.Memory
		app.GPU += r.GPU
	}
	for _, c := range pod.Spec.InitContainers {
		if c.RestartPolicy != nil {
			return app, fmt.Errorf("restartable init containers are not supported")
		}
		r, err := containerResources(c)
		if err != nil {
			return app, err
		}
		init.CPUMilli = max(init.CPUMilli, r.CPUMilli)
		init.Memory = max(init.Memory, r.Memory)
		init.GPU = max(init.GPU, r.GPU)
	}
	return WorkloadResources{max(app.CPUMilli, init.CPUMilli), max(app.Memory, init.Memory), max(app.GPU, init.GPU)}, nil
}

// RenderWorkload creates a sandbox-relative script and private input files.
func RenderWorkload(data commonIL.RetrievedPodData, dir, runtime string) error {
	var script strings.Builder
	script.WriteString("#!/bin/bash\nworkingPath=.\nexport INTERLINK_JOB_DIR=\"$PWD\"\n")
	script.WriteString(BashContainerFunctions)
	containerKinds := make(map[string]string)
	for _, set := range []struct {
		containers []v1.Container
		init       bool
	}{{data.Pod.Spec.InitContainers, true}, {data.Pod.Spec.Containers, false}} {
		for _, c := range set.containers {
			kind := "run-"
			if set.init {
				kind = "init-"
			}
			containerKinds[c.Name] = kind
			if err := os.WriteFile(filepath.Join(dir, kind+c.Name+".out"), nil, 0600); err != nil {
				return err
			}
			var wrapper strings.Builder
			wrapper.WriteString("#!/bin/bash\n")
			var env []v1.EnvVar
			vars := make(map[string]string)
			err := VisitContainerEnvironment(&data, c, func(err error) {
				log.Printf("workload environment: %v", err)
			}, func(e EnvironmentEntry) error {
				if !envNamePattern.MatchString(e.Name) || strings.ContainsRune(e.Value, 0) {
					return fmt.Errorf("invalid environment variable %q", e.Name)
				}
				if e.Source == "" {
					e.Value = expandKubernetesVars(e.Value, vars)
				}
				vars[e.Name] = e.Value
				env = append(env, v1.EnvVar{Name: e.Name, Value: e.Value})
				for _, prefix := range []string{"APPTAINERENV_", "SINGULARITYENV_"} {
					wrapper.WriteString("export " + prefix + e.Name + "=" + shellescape.Quote(e.Value) + "\n")
				}
				return nil
			})
			if err != nil {
				return err
			}
			wrapper.WriteString("if [ \"${CUDA_VISIBLE_DEVICES+x}\" = x ]; then\n")
			wrapper.WriteString("  export APPTAINERENV_CUDA_VISIBLE_DEVICES=\"$CUDA_VISIBLE_DEVICES\"\n")
			wrapper.WriteString("  export SINGULARITYENV_CUDA_VISIBLE_DEVICES=\"$CUDA_VISIBLE_DEVICES\"\n")
			wrapper.WriteString("fi\n")
			image := c.Image
			if strings.ContainsAny(image, "\x00\r\n") || strings.HasPrefix(image, "-") {
				return fmt.Errorf("invalid image for container %s", c.Name)
			}
			if !strings.Contains(image, "://") && !filepath.IsAbs(image) {
				image = "docker://" + image
			}
			mode := "exec"
			if len(c.Command) == 0 {
				mode = "run"
			}
			wrapper.WriteString("printf 'start " + c.Name + "\\n' >> \"$INTERLINK_JOB_DIR/pod.state\" || exit 1\n")
			wrapper.WriteString(shellescape.Quote(runtime) + " " + mode + " --cleanenv --containall --no-eval")
			cr, err := containerResources(c)
			if err != nil {
				return err
			}
			if cr.GPU > 0 {
				wrapper.WriteString(" --nv")
			}
			mounts, err := prepareMounts(data, c, dir)
			if err != nil {
				return err
			}
			for _, mount := range mounts {
				relative := strings.TrimPrefix(mount, dir+string(filepath.Separator))
				if relative == mount {
					return fmt.Errorf("mount outside job directory: %q", mount)
				}
				wrapper.WriteString(" --bind \"$INTERLINK_JOB_DIR\"/" + shellescape.Quote(relative))
			}
			wrapper.WriteString(" " + shellescape.Quote(image) + " \"$@\"\n")
			wrapper.WriteString("result=$?\nprintf 'exit " + c.Name + " %s\\n' \"$result\" >> \"$INTERLINK_JOB_DIR/pod.state\" || exit 1\nexit \"$result\"\n")
			wrapperPath := filepath.Join(dir, "container-"+c.Name+".sh")
			if err := os.WriteFile(wrapperPath, []byte(wrapper.String()), 0700); err != nil {
				return err
			}
			cmd := ExpandContainerArgs(c.Command, env)
			args := ExpandContainerArgs(c.Args, env)
			script.WriteString(BashContainerCommand(c.Name, set.init, []string{"bash", shellescape.Quote("./" + filepath.Base(wrapperPath))}, cmd, args) + "\n")
		}
	}
	script.WriteString(BashContainerWait)
	if err := os.WriteFile(filepath.Join(dir, "pod.state"), nil, 0600); err != nil {
		return err
	}
	metadata, err := json.Marshal(containerKinds)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "containers.json"), metadata, 0600); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "job.sh"), []byte(script.String()), 0700); err != nil {
		return err
	}
	return nil
}
