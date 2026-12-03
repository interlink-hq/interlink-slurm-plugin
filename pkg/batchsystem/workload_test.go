package batchsystem

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	commonIL "github.com/interlink-hq/interlink/pkg/interlink"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestValidateWorkloadRejectsUnsupportedNamespacesAndVolumeDevices(t *testing.T) {
	tests := map[string]func(*v1.Pod){
		"host PID": func(p *v1.Pod) { p.Spec.HostPID = true },
		"host IPC": func(p *v1.Pod) { p.Spec.HostIPC = true },
		"shared process namespace": func(p *v1.Pod) {
			share := true
			p.Spec.ShareProcessNamespace = &share
		},
		"volume devices": func(p *v1.Pod) {
			p.Spec.Containers[0].VolumeDevices = []v1.VolumeDevice{{Name: "disk", DevicePath: "/dev/disk"}}
		},
	}
	for name, modify := range tests {
		t.Run(name, func(t *testing.T) {
			pod := v1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "pod"},
				Spec:       v1.PodSpec{Containers: []v1.Container{{Name: "app", Image: "busybox"}}},
			}
			modify(&pod)
			if err := ValidateWorkload(commonIL.RetrievedPodData{Pod: pod}); err == nil {
				t.Fatal("unsupported workload was accepted")
			}
		})
	}
}

func TestRenderWorkloadEnvironmentAndSchedulerGPUVisibility(t *testing.T) {
	dir := t.TempDir()
	data := commonIL.RetrievedPodData{
		Pod: v1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pod"},
			Spec: v1.PodSpec{Containers: []v1.Container{{
				Name: "app", Image: "busybox", Command: []string{"echo"},
				Args: []string{"$(B)", "$(C)"},
				EnvFrom: []v1.EnvFromSource{{ConfigMapRef: &v1.ConfigMapEnvSource{
					LocalObjectReference: v1.LocalObjectReference{Name: "config"},
				}}},
				Env: []v1.EnvVar{{Name: "B", Value: "$(A)/data"}, {Name: "C", Value: "$(B)-$(RAW)"}},
			}}},
		},
		Containers: []commonIL.RetrievedContainer{{Name: "app", ConfigMaps: []v1.ConfigMap{{
			ObjectMeta: metav1.ObjectMeta{Name: "config"},
			Data:       map[string]string{"A": "foo", "RAW": "$(A)"},
		}}}},
	}
	if err := RenderWorkload(data, dir, "apptainer"); err != nil {
		t.Fatal(err)
	}
	wrapper, err := os.ReadFile(filepath.Join(dir, "container-app.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"export APPTAINERENV_A=foo",
		"export APPTAINERENV_RAW='$(A)'",
		"export APPTAINERENV_B=foo/data",
		"export APPTAINERENV_C='foo/data-$(A)'",
		`if [ "${CUDA_VISIBLE_DEVICES+x}" = x ]; then`,
		`export APPTAINERENV_CUDA_VISIBLE_DEVICES="$CUDA_VISIBLE_DEVICES"`,
		`export SINGULARITYENV_CUDA_VISIBLE_DEVICES="$CUDA_VISIBLE_DEVICES"`,
	} {
		if !strings.Contains(string(wrapper), want) {
			t.Errorf("container wrapper missing %q:\n%s", want, wrapper)
		}
	}
	job, err := os.ReadFile(filepath.Join(dir, "job.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(job), "echo foo/data 'foo/data-$(A)'") {
		t.Errorf("container args were not expanded in order:\n%s", job)
	}
}
