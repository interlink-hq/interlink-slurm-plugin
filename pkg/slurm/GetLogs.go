package slurm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/containerd/containerd/log"

	commonIL "github.com/interlink-hq/interlink/pkg/interlink"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	trace "go.opentelemetry.io/otel/trace"
)

// followPollInterval is how long a followed log waits before reading again.
var followPollInterval = 4 * time.Second

// followChunk is the most a followed log reads and sends at once, so that a large
// append costs a follower no more memory than this.
var followChunk = 64 << 10

// followReadRetries is how many reads in a row may fail before a followed log
// gives up. A network filesystem such as rclone can fail a read of a file the
// job is writing on another host; the next read usually works.
const followReadRetries = 5

// openLog opens a followed log. A variable so that tests can make it fail.
var openLog = os.Open

// hasJob reports whether the pod has a job. It reads h.JIDs under GangMu, as
// StopHandler does, so that a poll does not read the map while a delete or a
// gang submit writes it. A poll can wait behind a gang submit.
func (h *SidecarHandler) hasJob(ctx context.Context, podUID string) bool {
	h.GangMu.Lock()
	defer h.GangMu.Unlock()
	return checkIfJidExists(ctx, h.JIDs, podUID)
}

// containerEnded reports whether a followed container has nothing more to write:
// it wrote its status file, or the last status read reported it terminated, as for
// a job cancelled, timed out or killed before the container could write the file.
func containerEnded(podUID, container, statusPath string) bool {
	if _, err := os.Stat(statusPath); err == nil { //nolint:gosec // the pod's files, as GetLogsHandler reads them
		return true
	}
	return reportedTerminated(podUID, container)
}

// Logs in follow mode (get logs until the death of the container) with "kubectl -f".
// A positive req.Opts.LimitBytes is how many bytes it may still send.
func (h *SidecarHandler) GetLogsFollowMode(
	spanCtx context.Context,
	podUid string,
	w http.ResponseWriter,
	r *http.Request,
	path string,
	req commonIL.LogStruct,
	containerOutputPath string,
	containerOutput []byte,
	sessionContext string,
) error {
	// Follow until this file exist, that indicates the end of container, thus the end of following.
	containerStatusPath := path + "/run-" + req.ContainerName + ".status"
	// Get the offset of what we read.
	containerOutputLastOffset := len(containerOutput)
	sessionContextMessage := GetSessionContextMessage(sessionContext)
	log.G(h.Ctx).Debug(sessionContextMessage, "Check container status", containerStatusPath, " with current length/offset: ", containerOutputLastOffset)
	// As a kubelet does, a follow with LimitBytes stops once that many bytes are
	// sent: req.Opts.LimitBytes is what GetLogsHandler's answer left of the limit.
	remaining := -1
	if req.Opts.LimitBytes > 0 {
		remaining = req.Opts.LimitBytes
	}

	// /create makes the pod's directories before its job, also for a gang member
	// it buffers, and /delete removes at least one of them: a pod without a job
	// and without one of them was deleted.
	podDirs := []string{path, h.Config.DataRootFolder + req.Namespace + "-" + podUid}
	hadJob := false
	for {
		_, err := os.Stat(containerOutputPath) //nolint:gosec // the pod's files, as GetLogsHandler reads them
		if err == nil {
			log.G(h.Ctx).Debug(sessionContextMessage, "found for follow mode the container logs ", containerOutputPath)
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			// Case unknown error.
			return fmt.Errorf(sessionContextMessage+"could not open file to follow logs at %s error type: %s error: %w", containerOutputPath, fmt.Sprintf("%#v", err), err)
		}
		// A container that ended, a pod deleted or a caller gone before the log
		// appeared leaves nothing to follow.
		hasJob := h.hasJob(spanCtx, podUid)
		deleted := hadJob && !hasJob
		for _, dir := range podDirs {
			if _, dirErr := os.Stat(dir); !hasJob && errors.Is(dirErr, fs.ErrNotExist) { //nolint:gosec // the pod's own directories
				deleted = true
			}
		}
		if deleted || containerEnded(podUid, req.ContainerName, containerStatusPath) || r.Context().Err() != nil {
			log.G(h.Ctx).Info(sessionContextMessage, "Container ended before its log ", containerOutputPath, " appeared, exiting following mode...")
			return nil
		}
		hadJob = hadJob || hasJob
		// Case the file does not exist yet, we loop until it exist. Nothing is written
		// meanwhile: the headers are already sent, so the request does not time out.
		log.G(h.Ctx).Debug(sessionContextMessage, "Cannot open in follow mode the container logs ", containerOutputPath, " because it does not exist yet, sleeping before retrying...")
		time.Sleep(followPollInterval)
	}

	// Looping until we get end of job. The file is opened again at every read, at
	// the offset reached so far: on a network filesystem such as rclone an open
	// handle may never see what the job appends from another host.
	offset := int64(containerOutputLastOffset)
	isContainerDead := false
	failedReads := 0
	for {
		want := followChunk
		if remaining >= 0 && remaining < want {
			want = remaining
		}
		data, next, errRead := readLogFrom(containerOutputPath, offset, int64(want))
		n := len(data)
		if n > 0 {
			if _, err := w.Write(data); err != nil {
				return err
			}
		}
		offset = next
		if remaining >= 0 {
			remaining -= n
		}
		if errRead != nil {
			// Nothing is written to the stream: it is the job's log. A failed read is
			// tried again from the offset reached, which counts only copied bytes.
			failedReads++
			log.G(h.Ctx).Warning(sessionContextMessage, "reading the log in GetLogsFollowMode (", failedReads, " in a row): ", errRead)
			if failedReads >= followReadRetries || r.Context().Err() != nil {
				return errRead
			}
			time.Sleep(followPollInterval)
			continue
		}
		failedReads = 0
		// Flush otherwise it will take time to appear in kubectl logs.
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		} else {
			log.G(h.Ctx).Error(sessionContextMessage, "wrote some logs but could not flush because server does not support Flusher.")
		}
		if remaining == 0 {
			return nil
		}
		if n == want && r.Context().Err() == nil {
			// A full chunk: the log may already hold more, read it at once.
			continue
		}
		// The end of the log so far, but in follow mode, is the container still alive?
		if isContainerDead {
			// Container already marked as dead, and we tried to get logs one last time. Exiting the loop.
			log.G(h.Ctx).Info(sessionContextMessage, "Container was found dead and no more logs are found at this step, exiting following mode...")
			break
		}
		// Checking if container is dead (meaning the job ID is not in context anymore, OR if the status file exist,
		// OR if the status reported it terminated).
		switch {
		case !h.hasJob(spanCtx, podUid):
			// The JID disappeared, so the container is dead, probably from a POD delete request. Trying to get the latest log one last time.
			isContainerDead = true
			log.G(h.Ctx).Info(sessionContextMessage, "Container is found dead thanks to missing JID, reading last logs...")
		case containerEnded(podUid, req.ContainerName, containerStatusPath):
			// The status file exists or the status reported the container terminated. Trying to get the latest log one last time.
			isContainerDead = true
			log.G(h.Ctx).Info(sessionContextMessage, "Container is found dead thanks to status file or status, reading last logs...")
		case r.Context().Err() != nil:
			// The caller went away.
			return nil
		default:
			// The container is still alive: sleep, so the file system is not read again at once.
			time.Sleep(followPollInterval)
		}
	}
	// No error, err = nil
	return nil
}

// readLogFrom reads at most limit bytes of the file at path from offset, opening it
// again each time: on a network filesystem such as rclone an open handle may never
// see what the job appends from another host. A file that shrank below offset
// (truncated) is read again from the start; a missing file reads as empty. It
// returns what it read and the offset after it, also on a failed read.
func readLogFrom(path string, offset, limit int64) ([]byte, int64, error) {
	f, err := openLog(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, offset, nil
		}
		return nil, offset, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Size() < offset {
		offset = 0
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, offset, err
	}
	data, err := io.ReadAll(io.LimitReader(f, limit))
	return data, offset + int64(len(data)), err
}

// GetLogsHandler reads Jobs' output file to return what's logged inside.
// What's returned is based on the provided parameters (Tail/LimitBytes/Timestamps/etc)
func (h *SidecarHandler) GetLogsHandler(w http.ResponseWriter, r *http.Request) {
	start := time.Now().UnixMicro()
	tracer := otel.Tracer("interlink-API")
	spanCtx, span := tracer.Start(h.Ctx, "GetLogs", trace.WithAttributes(
		attribute.Int64("start.timestamp", start),
	))
	defer span.End()
	defer commonIL.SetDurationSpan(start, span)

	// For debugging purpose, when we have many kubectl logs, we can differentiate each one.
	sessionContext := GetSessionContext(r)
	sessionContextMessage := GetSessionContextMessage(sessionContext)

	log.G(h.Ctx).Info(sessionContextMessage, "Docker Sidecar: received GetLogs call")
	var req commonIL.LogStruct
	currentTime := time.Now()

	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		h.logErrorVerbose(sessionContextMessage+"error during ReadAll() in GetLogsHandler request body", spanCtx, w, err)
		return
	}

	err = json.Unmarshal(bodyBytes, &req)
	if err != nil {
		h.logErrorVerbose(sessionContextMessage+"error during Unmarshal() in GetLogsHandler request body", spanCtx, w, err)
		return
	}

	span.SetAttributes(
		attribute.String("pod.name", req.PodName),
		attribute.String("pod.namespace", req.Namespace),
		attribute.Int("opts.limitbytes", req.Opts.LimitBytes),
		attribute.Int("opts.since", req.Opts.SinceSeconds),
		attribute.Int64("opts.sincetime", req.Opts.SinceTime.UnixMicro()),
		attribute.Int("opts.tail", req.Opts.Tail),
		attribute.Bool("opts.follow", req.Opts.Follow),
		attribute.Bool("opts.previous", req.Opts.Previous),
		attribute.Bool("opts.timestamps", req.Opts.Timestamps),
	)

	// Resolve the job working directory.
	// Priority: 1) in-memory JIDs cache  2) WorkDir.path file on disk (survives sidecar restarts)
	// The metadata directory is always at the default DataRootFolder path and is
	// the reliable location for the WorkDir.path pointer file.
	metadataPath := h.Config.DataRootFolder + req.Namespace + "-" + req.PodUID
	path := metadataPath
	if jid, ok := (*h.JIDs)[req.PodUID]; ok && jid.WorkDir != "" {
		path = jid.WorkDir
	} else if workDirBytes, rdErr := os.ReadFile(metadataPath + "/WorkDir.path"); rdErr == nil && len(workDirBytes) > 0 {
		if workDirPath := strings.TrimSpace(string(workDirBytes)); workDirPath != "" {
			path = workDirPath
		}
	}
	containerOutputPath := path + "/run-" + req.ContainerName + ".out"
	var output []byte
	if req.Opts.Timestamps {
		// h.logErrorVerbose(sessionContextMessage+"unsupported option req.Opts.Timestamps, ignoring it", spanCtx, w, err)
		// TODO: support for timestamps.
		log.G(h.Ctx).Warning(sessionContextMessage, "unsupported option req.Opts.Timestamps, ignoring it")
		// return
	}
	containerOutput, err := h.ReadLogs(containerOutputPath, span, spanCtx, w, sessionContextMessage)
	if err != nil {
		log.G(h.Ctx).Warning(sessionContextMessage, "cannot find any container with this name, falling back to init containers")
		containerOutputPath := path + "/init-" + req.ContainerName + ".out"
		containerOutput, err = h.ReadLogs(containerOutputPath, span, spanCtx, w, sessionContextMessage)
		if err != nil {
			// Error already handled in waitAndReadLogs
			log.G(h.Ctx).Warning(sessionContextMessage, "cannot find any log for this container")
			return
		}
	}
	jobOutput, err := h.ReadLogs(path+"/"+"job.out", span, spanCtx, w, sessionContextMessage)
	if err != nil {
		// Error already handled in waitAndReadLogs
		return
	}

	output = append(output, jobOutput...)
	output = append(output, containerOutput...)

	returnedLogs := cutLogs(output, req.Opts.Tail, req.Opts.LimitBytes)

	if req.Opts.Timestamps && (req.Opts.SinceSeconds != 0 || !req.Opts.SinceTime.IsZero()) {
		temp := returnedLogs
		returnedLogs = ""
		splittedLogs := strings.Split(temp, "\n")
		timestampFormat := "2006-01-02T15:04:05.999999999Z"

		for _, Log := range splittedLogs {
			part := strings.SplitN(Log, " ", 2)
			timestampString := part[0]
			timestamp, err := time.Parse(timestampFormat, timestampString)
			if err != nil {
				continue
			}
			if req.Opts.SinceSeconds != 0 {
				if currentTime.Sub(timestamp).Seconds() > float64(req.Opts.SinceSeconds) {
					returnedLogs += Log + "\n"
				}
			} else {
				if timestamp.Sub(req.Opts.SinceTime).Seconds() >= 0 {
					returnedLogs += Log + "\n"
				}
			}
		}
	}

	commonIL.SetDurationSpan(start, span, commonIL.WithHTTPReturnCode(http.StatusOK))

	// w.Header().Set("Transfer-Encoding", "chunked")
	w.Header().Set("Content-Type", "text/plain")

	log.G(h.Ctx).Info(sessionContextMessage, "writing response headers and OK status")
	w.WriteHeader(http.StatusOK)

	log.G(h.Ctx).Info(sessionContextMessage, "writing response body len: ", len(returnedLogs))
	n, err := w.Write([]byte(returnedLogs))
	log.G(h.Ctx).Info(sessionContextMessage, "written response body len: ", n)
	if err != nil {
		h.logErrorVerbose(sessionContextMessage+"error during Write() in GetLogsHandler, could write bytes: "+strconv.Itoa(n), spanCtx, w, err)
		return
	}

	// Flush or else, it could be lost in the pipe.
	if f, ok := w.(http.Flusher); ok {
		log.G(h.Ctx).Debug(sessionContextMessage, "flushing after wrote response body bytes: "+strconv.Itoa(n))
		f.Flush()
	} else {
		log.G(h.Ctx).Error(sessionContextMessage, "wrote response body but could not flush because server does not support Flusher.")
		return
	}

	if req.Opts.Follow {
		if req.Opts.LimitBytes > 0 {
			// The follow sends only what the answer left of the limit.
			if req.Opts.LimitBytes -= n; req.Opts.LimitBytes <= 0 {
				return
			}
		}
		// The headers and the log so far are sent: an error now only ends the
		// stream, and goes to the plugin's log, not into the container's.
		err := h.GetLogsFollowMode(spanCtx, req.PodUID, w, r, path, req, containerOutputPath, containerOutput, sessionContext)
		if err != nil {
			span.AddEvent("follow mode error: " + err.Error())
			log.G(h.Ctx).Error(sessionContextMessage, "follow mode error: ", err)
		}
	}
}

// Goal: read the file if it exist. If not, return empty.
// Important to wait because if we don't wait and return empty array, it will generates a JSON unmarshall error in InterLink VK.
// Fail for any error not related to file not existing (eg: permission error will raise an error).
// Already handle error.
func (h *SidecarHandler) ReadLogs(logsPath string, span trace.Span, ctx context.Context, w http.ResponseWriter, sessionContextMessage string) ([]byte, error) {
	var output []byte
	var err error
	log.G(h.Ctx).Info(sessionContextMessage, "reading file ", logsPath)
	output, err = os.ReadFile(logsPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			log.G(h.Ctx).Info(sessionContextMessage, "file ", logsPath, " not found.")
			output = make([]byte, 0)
		} else {
			span.AddEvent("Error retrieving logs")
			h.logErrorVerbose(sessionContextMessage+"error during ReadFile() of readLogs() in GetLogsHandler of file "+logsPath, ctx, w, err)
			return nil, err
		}
	}
	return output, nil
}

// cutLogs is the part of output a kubelet would return: with tail, the last tail
// lines (a last line without its newline counts as one); else with limitBytes,
// the first limitBytes bytes; else all of it. The interLink API server refuses a
// request with both.
func cutLogs(output []byte, tail, limitBytes int) string {
	if tail > 0 {
		lines := strings.SplitAfter(string(output), "\n")
		if lines[len(lines)-1] == "" {
			lines = lines[:len(lines)-1]
		}
		if tail < len(lines) {
			lines = lines[len(lines)-tail:]
		}
		return strings.Join(lines, "")
	}
	if limitBytes > 0 && limitBytes < len(output) {
		return string(output[:limitBytes])
	}
	return string(output)
}
