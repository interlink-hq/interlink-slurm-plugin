package htcondor

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	commonIL "github.com/interlink-hq/interlink/pkg/interlink"
	"github.com/intertwin-eu/interlink-slurm-plugin/pkg/batchsystem"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

var terseSubmit = regexp.MustCompile(`^([0-9]+\.0)(?:\s+-\s+([0-9]+\.0))?$`)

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

func respond(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(value); err != nil {
		// The response may already have been written.
		fmt.Fprintf(os.Stderr, "HTCondor response encoding failed: %v\n", err)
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
	dir, err := h.podDir(data.Pod.Namespace, string(data.Pod.UID))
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
	if err = os.Mkdir(dir, 0700); err != nil {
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
	if err := h.render(data, dir); err != nil {
		if cleanupErr := os.RemoveAll(dir); cleanupErr != nil {
			err = errors.Join(err, cleanupErr)
		}
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	args := []string{"-terse"}
	if h.Config.CollectorHost != "" {
		args = append(args, "-pool", h.Config.CollectorHost)
	}
	if h.Config.ScheddName != "" {
		if err := os.WriteFile(filepath.Join(dir, "job.spool"), nil, 0600); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		args = append(args, "-remote", h.Config.ScheddName)
	}
	args = append(args, filepath.Join(dir, "job.sub"))
	out, err := h.run(r.Context(), h.Config.SubmitPath, args...)
	if err != nil {
		http.Error(w, "submission outcome unknown; reconciliation required: "+err.Error(), http.StatusBadGateway)
		return
	}
	match := terseSubmit.FindStringSubmatch(strings.TrimSpace(string(out)))
	if match == nil || (match[2] != "" && match[1] != match[2]) {
		http.Error(w, "unrecognized submission response; reconciliation required", http.StatusBadGateway)
		return
	}
	id := match[1]
	if err := os.WriteFile(filepath.Join(dir, "job.id"), []byte(id+"\n"), 0600); err != nil {
		// Retain the directory if persistence fails: a retry must not duplicate the job.
		http.Error(w, fmt.Sprintf("job %s submitted but could not persist its ID: %v; reconciliation required", id, err), http.StatusInternalServerError)
		return
	}
	respond(w, commonIL.CreateStruct{PodUID: string(data.Pod.UID), PodJID: id})
}

func (h *Handler) CreatePodGroupHandler(w http.ResponseWriter, _ *http.Request) {
	http.Error(w, "HTCondor pod-group creation is not supported", http.StatusNotImplemented)
}

func (h *Handler) StopHandler(w http.ResponseWriter, r *http.Request) {
	var pod v1.Pod
	if err := decode(r, &pod); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	dir, err := h.podDir(pod.Namespace, string(pod.UID))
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
	if _, err := h.run(r.Context(), h.Config.RemovePath, append(h.schedulerArgs(true), id)...); err != nil {
		ad, lookupErr := h.lookup(r.Context(), id)
		if lookupErr != nil || (ad.JobStatus != 3 && ad.JobStatus != 4) {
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

func (h *Handler) progress(r *http.Request, dir, id string, ad jobAd) (map[string]batchsystem.WorkloadState, error) {
	var data []byte
	var err error
	if ad.JobStatus == 2 {
		args := append(h.schedulerArgs(true), "-no-stdout", "-maxbytes", "1048576", id, "pod.state")
		data, err = h.run(r.Context(), h.Config.TailPath, args...)
		if len(data) >= 1048576 {
			return nil, fmt.Errorf("container state exceeds live transfer limit")
		}
	} else {
		if err := h.retrieveOutput(r.Context(), dir, id, ad); err != nil {
			return nil, err
		}
		data, err = os.ReadFile(filepath.Join(dir, "pod.state"))
	}
	if err != nil {
		return nil, err
	}
	return batchsystem.ParseWorkloadState(data)
}

func containerStatus(c v1.Container, ad jobAd, state batchsystem.WorkloadState) v1.ContainerStatus {
	s := v1.ContainerStatus{Name: c.Name, Image: c.Image}
	found := state.ExitCode != nil
	var code int32
	if found {
		code = *state.ExitCode
	}
	terminal := ad.JobStatus == 3 || ad.JobStatus == 4
	if found || terminal {
		if !found {
			code = 1
			if ad.ExitCode != nil && *ad.ExitCode != 0 {
				code = *ad.ExitCode
			}
			if ad.ExitBySignal {
				code = 128 + ad.ExitSignal
			}
		}
		reason := "Completed"
		if code != 0 {
			reason = "Error"
		}
		s.State.Terminated = &v1.ContainerStateTerminated{ExitCode: code, Reason: reason}
		if ad.JobStartDate > 0 {
			s.State.Terminated.StartedAt = metav1.NewTime(time.Unix(ad.JobStartDate, 0).UTC())
		}
		if ad.CompletionDate > 0 {
			s.State.Terminated.FinishedAt = metav1.NewTime(time.Unix(ad.CompletionDate, 0).UTC())
		}
		return s
	}
	if ad.JobStatus == 2 && state.Started {
		s.State.Running = &v1.ContainerStateRunning{}
		if ad.JobStartDate > 0 {
			s.State.Running.StartedAt = metav1.NewTime(time.Unix(ad.JobStartDate, 0).UTC())
		}
		s.Ready = true
		return s
	}
	reason, message := "ContainerCreating", ""
	if ad.JobStatus == 5 {
		reason, message = "JobHeld", ad.HoldReason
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
		if _, err := h.run(r.Context(), h.Config.StatusPath, append(h.schedulerArgs(false), "-total")...); err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		respond(w, commonIL.PingResponse{Status: "ok"})
		return
	}
	statuses := make([]commonIL.PodStatus, 0, len(pods))
	for _, pod := range pods {
		dir, err := h.podDir(pod.Namespace, string(pod.UID))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		id, err := readJobID(dir)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		ad, err := h.lookup(r.Context(), id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		progress, err := h.progress(r, dir, id, ad)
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
				cs := containerStatus(c, ad, progress[c.Name])
				*set.target = append(*set.target, cs)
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
	dir, err := h.podDir(req.Namespace, req.PodUID)
	if err != nil || len(validation.IsDNS1123Label(req.ContainerName)) != 0 {
		http.Error(w, "invalid pod or container identity", http.StatusBadRequest)
		return
	}
	id, err := readJobID(dir)
	if err != nil {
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
	name := prefix + req.ContainerName + ".out"
	ad, err := h.lookup(r.Context(), id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if ad.JobStatus == 2 {
		progress, err := h.progress(r, dir, id, ad)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		if !progress[req.ContainerName].Started {
			w.Header().Set("Content-Type", "text/plain")
			return
		}
		args := append(h.schedulerArgs(true), "-no-stdout", "-maxbytes", "10485760", id, name)
		data, err := h.run(r.Context(), h.Config.TailPath, args...)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		if req.Opts.Tail > 0 {
			lines := strings.SplitAfter(string(data), "\n")
			if len(lines) > 0 && lines[len(lines)-1] == "" {
				lines = lines[:len(lines)-1]
			}
			if len(lines) > req.Opts.Tail {
				lines = lines[len(lines)-req.Opts.Tail:]
			}
			data = []byte(strings.Join(lines, ""))
		}
		if req.Opts.LimitBytes > 0 && len(data) > req.Opts.LimitBytes {
			data = data[:req.Opts.LimitBytes]
		}
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("X-InterLink-Log-Max-Bytes", "10485760")
		if _, err := w.Write(data); err != nil {
			log.Printf("HTCondor log response: %v", err)
		}
		return
	}
	if ad.JobStatus == 5 || ad.JobStatus == 6 || ad.JobStatus == 7 {
		http.Error(w, "HTCondor logs are temporarily unavailable while the job is held, transferring, or suspended", http.StatusServiceUnavailable)
		return
	}
	if err := h.retrieveOutput(r.Context(), dir, id, ad); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	file, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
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
		log.Printf("HTCondor log response: %v", err)
	}
}

func (h *Handler) SystemInfoHandler(w http.ResponseWriter, r *http.Request) {
	out, err := h.run(r.Context(), h.Config.StatusPath, append(h.schedulerArgs(false), "-total")...)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	respond(w, struct {
		Status    string `json:"status"`
		Connected bool   `json:"htcondor_connected"`
		Output    string `json:"output"`
	}{"ok", true, string(out)})
}
