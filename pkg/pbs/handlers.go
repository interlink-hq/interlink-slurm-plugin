package pbs

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"al.essio.dev/pkg/shellescape"
	commonIL "github.com/interlink-hq/interlink/pkg/interlink"
	"github.com/intertwin-eu/interlink-slurm-plugin/pkg/batchsystem"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

func decode(r *http.Request, target any) error {
	defer r.Body.Close()
	d := json.NewDecoder(io.LimitReader(r.Body, 16<<20))
	if err := d.Decode(target); err != nil {
		return err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("request contains trailing or invalid JSON")
	}
	return nil
}

func respond(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(data); err != nil {
		log.Printf("PBS response encoding: %v", err)
	}
}

func (h *Handler) SubmitHandler(w http.ResponseWriter, r *http.Request) {
	var data commonIL.RetrievedPodData
	if err := decode(r, &data); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := batchsystem.ValidateWorkload(data); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	dir, err := batchsystem.WorkloadDirectory(h.Config.DataRootFolder, data.Pod.Namespace, string(data.Pod.UID))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		if errors.Is(err, os.ErrExist) {
			id, idErr := readJobID(dir)
			if idErr == nil {
				respond(w, commonIL.CreateStruct{PodUID: string(data.Pod.UID), PodJID: id})
			} else {
				http.Error(w, "existing submission has no valid job ID; reconciliation required", http.StatusConflict)
			}
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	resources, err := batchsystem.PodResources(data.Pod)
	if err == nil {
		err = batchsystem.RenderWorkload(data, dir, h.Config.SingularityPath)
	}
	launcher := filepath.Join(dir, "job.pbs")
	if err == nil {
		script := "#!/bin/bash\ncd " + shellescape.Quote(dir) + " || exit 1\nexec /bin/bash job.sh\n"
		err = os.WriteFile(launcher, []byte(script), 0700)
	}
	if err != nil {
		if cleanupErr := os.RemoveAll(dir); cleanupErr != nil {
			err = errors.Join(err, cleanupErr)
		}
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	selectSpec := fmt.Sprintf("select=1:ncpus=%d:mem=%dmb", ceilDiv(resources.CPUMilli, 1000), ceilDiv(resources.Memory, 1024*1024))
	if resources.GPU > 0 {
		selectSpec += fmt.Sprintf(":ngpus=%d", resources.GPU)
	}
	args := []string{"-S", "/bin/bash", "-l", "-r", "n", selectSpec, "-o", filepath.Join(dir, "scheduler.out"), "-e", filepath.Join(dir, "scheduler.err")}
	if h.Config.Queue != "" {
		args = append(args, "-q", h.Config.Queue)
	}
	args = append(args, launcher)
	out, err := h.run(r.Context(), h.Config.QsubPath, args...)
	if err != nil {
		http.Error(w, "submission outcome unknown; reconciliation required: "+err.Error(), http.StatusBadGateway)
		return
	}
	id := strings.TrimSpace(string(out))
	if !jobIDPattern.MatchString(id) {
		http.Error(w, "unrecognized qsub response; reconciliation required", http.StatusBadGateway)
		return
	}
	if err := os.WriteFile(filepath.Join(dir, "job.id"), []byte(id+"\n"), 0600); err != nil {
		http.Error(w, fmt.Sprintf("job %s submitted but could not persist its ID: %v; reconciliation required", id, err), http.StatusInternalServerError)
		return
	}
	respond(w, commonIL.CreateStruct{PodUID: string(data.Pod.UID), PodJID: id})
}

func (h *Handler) CreatePodGroupHandler(w http.ResponseWriter, _ *http.Request) {
	http.Error(w, "PBS pod-group creation is not supported", http.StatusNotImplemented)
}

func (h *Handler) StopHandler(w http.ResponseWriter, r *http.Request) {
	var pod v1.Pod
	if err := decode(r, &pod); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	dir, err := batchsystem.WorkloadDirectory(h.Config.DataRootFolder, pod.Namespace, string(pod.UID))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	id, err := readJobID(dir)
	if errors.Is(err, os.ErrNotExist) {
		if _, statErr := os.Stat(dir); errors.Is(statErr, os.ErrNotExist) {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Error(w, "submission has no job ID; reconciliation required", http.StatusConflict)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if _, err := h.run(r.Context(), h.Config.QdelPath, id); err != nil {
		j, lookupErr := h.lookup(r.Context(), id)
		if lookupErr != nil || (j.State != "F" && j.State != "C") {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
	}
	if err := os.RemoveAll(dir); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func containerStatus(c v1.Container, j job, state batchsystem.WorkloadState) v1.ContainerStatus {
	s := v1.ContainerStatus{Name: c.Name, Image: c.Image}
	terminal := j.State == "F" || j.State == "C"
	if state.ExitCode != nil || terminal {
		var code int32
		if state.ExitCode != nil {
			code = *state.ExitCode
		} else {
			code = 1
			if j.ExitStatus != nil && *j.ExitStatus > 0 {
				code = *j.ExitStatus
			}
		}
		reason := "Completed"
		if code != 0 {
			reason = "Error"
		}
		s.State.Terminated = &v1.ContainerStateTerminated{ExitCode: code, Reason: reason}
		return s
	}
	if (j.State == "R" || j.State == "E") && state.Started {
		s.State.Running = &v1.ContainerStateRunning{}
		s.Ready = true
		return s
	}
	reason, message := "ContainerCreating", ""
	if j.State == "H" || j.State == "S" || j.State == "U" {
		reason, message = "PBSJobHeld", j.Comment
	}
	s.State.Waiting = &v1.ContainerStateWaiting{Reason: reason, Message: message}
	return s
}

func (h *Handler) StatusHandler(w http.ResponseWriter, r *http.Request) {
	var pods []v1.Pod
	if err := decode(r, &pods); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if len(pods) == 0 {
		if _, err := h.run(r.Context(), h.Config.QstatPath, "-B", "-f", "-F", "json"); err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		respond(w, commonIL.PingResponse{Status: "ok"})
		return
	}
	statuses := make([]commonIL.PodStatus, 0, len(pods))
	for _, pod := range pods {
		dir, err := batchsystem.WorkloadDirectory(h.Config.DataRootFolder, pod.Namespace, string(pod.UID))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		id, err := readJobID(dir)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		j, err := h.lookup(r.Context(), id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		raw, err := os.ReadFile(filepath.Join(dir, "pod.state"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		progress, err := batchsystem.ParseWorkloadState(raw)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		status := commonIL.PodStatus{PodName: pod.Name, PodNamespace: pod.Namespace, PodUID: string(pod.UID), JobID: id, Containers: []v1.ContainerStatus{}, InitContainers: []v1.ContainerStatus{}}
		for _, set := range []struct {
			containers []v1.Container
			target     *[]v1.ContainerStatus
		}{{pod.Spec.InitContainers, &status.InitContainers}, {pod.Spec.Containers, &status.Containers}} {
			for _, c := range set.containers {
				if len(validation.IsDNS1123Label(c.Name)) != 0 {
					http.Error(w, "invalid container name", http.StatusBadRequest)
					return
				}
				*set.target = append(*set.target, containerStatus(c, j, progress[c.Name]))
			}
		}
		statuses = append(statuses, status)
	}
	respond(w, statuses)
}

func (h *Handler) GetLogsHandler(w http.ResponseWriter, r *http.Request) {
	var req commonIL.LogStruct
	if err := decode(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Opts.Follow || req.Opts.Previous || req.Opts.Timestamps || req.Opts.SinceSeconds != 0 || !req.Opts.SinceTime.IsZero() || req.Opts.Tail < 0 || req.Opts.LimitBytes < 0 {
		http.Error(w, "requested log options are not supported", http.StatusNotImplemented)
		return
	}
	dir, err := batchsystem.WorkloadDirectory(h.Config.DataRootFolder, req.Namespace, req.PodUID)
	if err != nil || len(validation.IsDNS1123Label(req.ContainerName)) != 0 {
		http.Error(w, "invalid pod or container identity", http.StatusBadRequest)
		return
	}
	if _, err := readJobID(dir); err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	metadata, err := os.ReadFile(filepath.Join(dir, "containers.json"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	var containers map[string]string
	if err := json.Unmarshal(metadata, &containers); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	prefix, found := containers[req.ContainerName]
	if !found || (prefix != "run-" && prefix != "init-") {
		http.Error(w, "unknown container", http.StatusNotFound)
		return
	}
	file, err := os.Open(filepath.Join(dir, prefix+req.ContainerName+".out"))
	if errors.Is(err, os.ErrNotExist) {
		w.Header().Set("Content-Type", "text/plain")
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer file.Close()
	if req.Opts.Tail > 0 {
		offset, err := batchsystem.TailOffset(file, req.Opts.Tail)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if _, err := file.Seek(offset, io.SeekStart); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	var reader io.Reader = file
	if req.Opts.LimitBytes > 0 {
		reader = io.LimitReader(file, int64(req.Opts.LimitBytes))
	}
	w.Header().Set("Content-Type", "text/plain")
	if _, err := io.Copy(w, reader); err != nil {
		log.Printf("PBS log response: %v", err)
	}
}

func (h *Handler) SystemInfoHandler(w http.ResponseWriter, r *http.Request) {
	out, err := h.run(r.Context(), h.Config.QstatPath, "-B", "-f", "-F", "json")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	respond(w, struct {
		Status    string `json:"status"`
		Connected bool   `json:"pbs_connected"`
		Output    string `json:"output"`
	}{"ok", true, strings.TrimSpace(string(out))})
}
