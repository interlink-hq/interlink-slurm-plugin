package htcondor

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	commonIL "github.com/interlink-hq/interlink/pkg/interlink"
	"github.com/intertwin-eu/interlink-slurm-plugin/pkg/batchsystem"
)

func (h *Handler) render(data commonIL.RetrievedPodData, dir string) error {
	r, err := batchsystem.PodResources(data.Pod)
	if err != nil {
		return err
	}
	if err := batchsystem.RenderWorkload(data, dir, h.Config.SingularityPath); err != nil {
		return err
	}
	inputs := []string{"job.sh", "pod.state"}
	outputs := []string{"pod.state"}
	for _, c := range data.Pod.Spec.InitContainers {
		logFile := "init-" + c.Name + ".out"
		inputs = append(inputs, "container-"+c.Name+".sh", logFile)
		outputs = append(outputs, logFile)
	}
	for _, c := range data.Pod.Spec.Containers {
		logFile := "run-" + c.Name + ".out"
		inputs = append(inputs, "container-"+c.Name+".sh", logFile)
		outputs = append(outputs, logFile)
	}
	if _, err := os.Stat(filepath.Join(dir, "volumes")); err == nil {
		inputs = append(inputs, "volumes")
	} else if !os.IsNotExist(err) {
		return err
	}
	submit := fmt.Sprintf("universe = vanilla\nexecutable = /bin/bash\ntransfer_executable = false\narguments = job.sh\ninitialdir = %s\noutput = scheduler.out\nerror = scheduler.err\nlog = scheduler.log\nshould_transfer_files = YES\nwhen_to_transfer_output = ON_EXIT\ntransfer_input_files = %s\ntransfer_output_files = %s\nrequest_cpus = %d\nrequest_memory = %dMB\nrequest_gpus = %d\nqueue 1\n",
		dir, strings.Join(inputs, ","), strings.Join(outputs, ","), ceilDiv(r.CPUMilli, 1000), ceilDiv(r.Memory, 1000000), r.GPU)
	return os.WriteFile(filepath.Join(dir, "job.sub"), []byte(submit), 0600)
}

func ceilDiv(n, d int64) int64 {
	if n%d == 0 {
		return n / d
	}
	return n/d + 1
}
