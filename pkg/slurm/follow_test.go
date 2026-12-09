package slurm

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	commonIL "github.com/interlink-hq/interlink/pkg/interlink"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// followEndTimeout is how long a followed log that must end may take.
const followEndTimeout = 5 * time.Second

// streamRecorder records a streamed answer that the test reads while the handler
// still writes. headed is closed when the headers are sent, wrote by the first
// write of some bytes.
type streamRecorder struct {
	mu         sync.Mutex
	buf        bytes.Buffer
	header     http.Header
	headed     chan struct{}
	wrote      chan struct{}
	headedOnce sync.Once
	once       sync.Once
	maxWrite   int
}

func (s *streamRecorder) Header() http.Header { return s.header }

func (s *streamRecorder) WriteHeader(int) { s.headedOnce.Do(func() { close(s.headed) }) }

func (s *streamRecorder) Flush() {}

func (s *streamRecorder) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(p) > 0 {
		s.once.Do(func() { close(s.wrote) })
	}
	s.maxWrite = max(s.maxWrite, len(p))
	return s.buf.Write(p)
}

// MaxWrite is the size of the largest write so far.
func (s *streamRecorder) MaxWrite() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.maxWrite
}

func (s *streamRecorder) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// followed is a /getLogs request with Follow in progress.
type followed struct {
	out    *streamRecorder
	done   chan struct{}
	cancel context.CancelFunc
}

func (f *followed) ended(within time.Duration) bool {
	select {
	case <-f.done:
		return true
	case <-time.After(within):
		return false
	}
}

func fastFollow(t *testing.T) {
	t.Helper()
	saved := followPollInterval
	followPollInterval = 10 * time.Millisecond
	t.Cleanup(func() { followPollInterval = saved })
	resetStatusCache()
	t.Cleanup(resetStatusCache)
}

// followLogs starts /getLogs with Follow for one container and returns once the
// handler has sent its headers, after it read the log so far.
func followLogs(t *testing.T, h *SidecarHandler, pod *v1.Pod, container string) *followed {
	t.Helper()
	return followLogsWith(t, h, pod, container, commonIL.ContainerLogOpts{Follow: true})
}

func followLogsWith(t *testing.T, h *SidecarHandler, pod *v1.Pod, container string, opts commonIL.ContainerLogOpts) *followed {
	t.Helper()
	body, err := json.Marshal(commonIL.LogStruct{
		Namespace:     pod.Namespace,
		PodUID:        string(pod.UID),
		PodName:       pod.Name,
		ContainerName: container,
		Opts:          opts,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	f := &followed{out: &streamRecorder{header: http.Header{}, headed: make(chan struct{}), wrote: make(chan struct{})}, done: make(chan struct{}), cancel: cancel}
	t.Cleanup(func() {
		cancel()
		if !f.ended(followEndTimeout) {
			t.Error("the follow did not end after the caller left")
		}
	})
	req := httptest.NewRequest(http.MethodGet, "/getLogs", bytes.NewReader(body)).WithContext(ctx)
	go func() {
		defer close(f.done)
		h.GetLogsHandler(f.out, req)
	}()
	select {
	case <-f.out.headed:
	case <-time.After(followEndTimeout):
		t.Fatal("the followed log sent no headers")
	}
	return f
}

func reportStatus(uid string, state v1.ContainerState) {
	storeStatuses([]commonIL.PodStatus{{PodUID: uid, Containers: []v1.ContainerStatus{{Name: testContainer, State: state}}}}, time.Now())
}

// A log much longer than one chunk, written together with the status file,
// arrives whole: after a full chunk the follow reads again at once, before it
// looks at whether the container ended.
func TestFollowDrainsTheLogAfterTheContainerEnded(t *testing.T) {
	fastFollow(t)
	saved := followChunk
	followChunk = 4
	t.Cleanup(func() { followChunk = saved })
	h, pod := followedPod(t, true, false)
	reportStatus(string(pod.UID), v1.ContainerState{Running: &v1.ContainerStateRunning{}})
	f := followLogs(t, h, pod, testContainer)
	<-f.out.wrote
	time.Sleep(5 * followPollInterval)
	want := "hello\n" + strings.Repeat("0123456789", 10)
	dir := memberDir(h.Config.DataRootFolder, string(pod.UID))
	if err := os.WriteFile(dir+"/run-main.out", []byte(want), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/run-main.status", []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !f.ended(followEndTimeout) {
		t.Fatal("the followed log did not end")
	}
	if out := f.out.String(); out != want {
		t.Fatalf("followed %d bytes, want %d", len(out), len(want))
	}
}

// A failed read of the followed log, such as EIO on a network filesystem, is tried
// again, and the follow goes on from where it was.
func TestFollowRetriesFailedReads(t *testing.T) {
	fastFollow(t)
	h, pod := followedPod(t, true, false)
	var failures atomic.Int32
	saved := openLog
	t.Cleanup(func() { openLog = saved })
	openLog = func(name string) (*os.File, error) {
		if failures.Add(-1) >= 0 {
			return nil, &fs.PathError{Op: "open", Path: name, Err: syscall.EIO}
		}
		failures.Store(0)
		return os.Open(name) //nolint:gosec // the test's own log
	}
	f := followLogs(t, h, pod, testContainer)
	// The next two reads of the log fail.
	failures.Store(2)
	dir := memberDir(h.Config.DataRootFolder, string(pod.UID))
	log, err := os.OpenFile(dir+"/run-main.out", os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := log.WriteString("world\n"); err != nil {
		t.Fatal(err)
	}
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/run-main.status", []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !f.ended(followEndTimeout) {
		t.Fatal("the followed log did not end")
	}
	if out := f.out.String(); out != helloWorld {
		t.Fatalf("followed log = %q, want %q", out, helloWorld)
	}
}

const jobWorkDirAnnotation = "slurm-job.vk.io/job-workdir"

// helloWorld is a log of two lines.
const helloWorld = "hello\nworld\n"

// A followed log ends when the container ends, also when the job ended before the
// container could write its status file (timed out, cancelled, a killed rank), and
// when the container ends or the pod is deleted before the log exists.
func TestFollowEndsWithTheContainer(t *testing.T) {
	timedOut := v1.ContainerState{Terminated: &v1.ContainerStateTerminated{ExitCode: 15, Reason: ReasonSlurmJobTimeout}}
	deleteFollowed := func(t *testing.T, h *SidecarHandler, pod *v1.Pod) {
		if err := deletePod(h, *pod); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name   string
		log    bool // run-main.out exists
		status bool // run-main.status exists
		// during runs once the follow has written its first bytes.
		during func(t *testing.T, h *SidecarHandler, pod *v1.Pod)
		// noJob: the pod has no job, as a gang member still buffered.
		noJob bool
		// keptWorkDir: the pod has its own work directory, which /delete keeps.
		keptWorkDir bool
		// sharedFS: the pod has its own work directory and SHARED_FS is set, so
		// /delete keeps the metadata directory.
		sharedFS bool
		// deletedFirst: the pod is deleted before the follow starts.
		deletedFirst bool
	}{
		{name: "status file", log: true, status: true},
		{name: "reported terminated without a status file", log: true, during: func(_ *testing.T, _ *SidecarHandler, pod *v1.Pod) {
			reportStatus(string(pod.UID), timedOut)
		}},
		{name: "reported terminated before the log existed", during: func(_ *testing.T, _ *SidecarHandler, pod *v1.Pod) {
			reportStatus(string(pod.UID), timedOut)
		}},
		{name: "deleted before the log existed", during: func(t *testing.T, h *SidecarHandler, pod *v1.Pod) {
			time.Sleep(20 * followPollInterval)
			deleteFollowed(t, h, pod)
		}},
		{name: "job gone before the log existed, directories kept", during: func(_ *testing.T, h *SidecarHandler, pod *v1.Pod) {
			// As when /delete fails to remove the directories: the follow ends on
			// a job it saw disappear, so let it poll once first.
			time.Sleep(20 * followPollInterval)
			h.GangMu.Lock()
			delete(*h.JIDs, string(pod.UID))
			h.GangMu.Unlock()
		}},
		{name: "deleted while running", log: true, during: deleteFollowed},
		{name: "deleted before it got a job", noJob: true, during: func(t *testing.T, h *SidecarHandler, pod *v1.Pod) {
			// The follow ends on a pod directory it saw disappear: let it poll once first.
			time.Sleep(20 * followPollInterval)
			deleteFollowed(t, h, pod)
		}},
		{name: "deleted before the follow started", noJob: true, deletedFirst: true},
		{name: "deleted before it got a job, shared filesystem", noJob: true, sharedFS: true, during: func(t *testing.T, h *SidecarHandler, pod *v1.Pod) {
			time.Sleep(20 * followPollInterval)
			deleteFollowed(t, h, pod)
		}},
		{name: "deleted before it got a job, work directory kept", noJob: true, keptWorkDir: true, during: func(t *testing.T, h *SidecarHandler, pod *v1.Pod) {
			time.Sleep(20 * followPollInterval)
			deleteFollowed(t, h, pod)
		}},
		{name: "log unreadable", log: true, during: func(t *testing.T, h *SidecarHandler, pod *v1.Pod) {
			// A directory opens, but reading it fails every time.
			log := memberDir(h.Config.DataRootFolder, string(pod.UID)) + "/run-main.out"
			if err := os.Remove(log); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(log, 0o755); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fastFollow(t)
			h, pod := followedPod(t, tt.log, tt.status)
			if tt.noJob {
				delete(*h.JIDs, string(pod.UID))
			}
			if tt.keptWorkDir || tt.sharedFS {
				// The follow finds the work directory through WorkDir.path, which
				// /create writes before the job.
				pod.Annotations = map[string]string{jobWorkDirAnnotation: t.TempDir()}
				if tt.keptWorkDir {
					pod.Annotations["slurm-job.vk.io/no-clean-workdir"] = strconv.FormatBool(true)
				}
				if tt.sharedFS {
					t.Setenv("SHARED_FS", "true")
				}
				workDir := getJobWorkDir(h.Config, pod.Annotations, pod.Namespace, string(pod.UID))
				if err := os.MkdirAll(workDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(memberDir(h.Config.DataRootFolder, string(pod.UID))+"/WorkDir.path", []byte(workDir), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if _, err := os.Stat(workDir); tt.keptWorkDir && err != nil {
						t.Errorf("/delete removed the kept work directory: %v", err)
					}
					if _, err := os.Stat(memberDir(h.Config.DataRootFolder, string(pod.UID))); tt.sharedFS && err != nil {
						t.Errorf("/delete removed the metadata directory: %v", err)
					}
				})
			}
			if tt.deletedFirst {
				deleteFollowed(t, h, pod)
			}
			f := followLogs(t, h, pod, testContainer)
			if tt.during != nil {
				tt.during(t, h, pod)
			}
			if !f.ended(followEndTimeout) {
				t.Fatal("the followed log did not end")
			}
			// The stream holds the log and nothing else: no notice, no error text.
			want := ""
			if tt.log {
				want = "hello\n"
			}
			if out := f.out.String(); out != want {
				t.Fatalf("followed log = %q, want %q", out, want)
			}
		})
	}

	// Negative control: the log of a running container is followed until the
	// caller goes away, also while the log does not exist yet, and so is the log
	// of a gang member still buffered, which has its directories but no job.
	for _, c := range []struct {
		name         string
		logFile, job bool
	}{{"container running", true, true}, {"no log yet", false, true}, {"buffered gang member", false, false}} {
		t.Run(c.name, func(t *testing.T) {
			fastFollow(t)
			h, pod := followedPod(t, c.logFile, false)
			if !c.job {
				delete(*h.JIDs, string(pod.UID))
			}
			reportStatus(string(pod.UID), v1.ContainerState{Running: &v1.ContainerStateRunning{}})
			f := followLogs(t, h, pod, testContainer)
			if f.ended(200 * time.Millisecond) {
				t.Fatal("the log of a running container stopped being followed")
			}
			f.cancel()
			if !f.ended(followEndTimeout) {
				t.Fatal("the followed log did not end when the caller went away")
			}
		})
	}
}

// A followed log sees what the job writes after the follow started even when the
// file is replaced, as a network filesystem can present appends from another host:
// the file is opened again at every read instead of read through one handle.
func TestFollowSeesAppendsThroughANewFile(t *testing.T) {
	fastFollow(t)
	h, pod := followedPod(t, true, false)
	reportStatus(string(pod.UID), v1.ContainerState{Running: &v1.ContainerStateRunning{}})
	f := followLogs(t, h, pod, testContainer)
	<-f.out.wrote
	dir := memberDir(h.Config.DataRootFolder, string(pod.UID))
	tmp := dir + "/run-main.out.new"
	if err := os.WriteFile(tmp, []byte(helloWorld), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, dir+"/run-main.out"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	reportStatus(string(pod.UID), v1.ContainerState{Terminated: &v1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed"}})
	if !f.ended(followEndTimeout) {
		t.Fatal("the followed log did not end")
	}
	if out := f.out.String(); out != helloWorld {
		t.Fatalf("followed log = %q", out)
	}
}

// A log truncated while followed, as by a job that runs again, is read again
// from its start, once.
func TestFollowRereadsATruncatedLog(t *testing.T) {
	fastFollow(t)
	h, pod := followedPod(t, true, false)
	reportStatus(string(pod.UID), v1.ContainerState{Running: &v1.ContainerStateRunning{}})
	f := followLogs(t, h, pod, testContainer)
	<-f.out.wrote
	dir := memberDir(h.Config.DataRootFolder, string(pod.UID))
	if err := os.WriteFile(dir+"/run-main.out", []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	reportStatus(string(pod.UID), v1.ContainerState{Terminated: &v1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed"}})
	if !f.ended(followEndTimeout) {
		t.Fatal("the followed log did not end")
	}
	if out := f.out.String(); out != "hello\nx\n" {
		t.Fatalf("followed log = %.40q (%d bytes), want %q", out, len(out), "hello\nx\n")
	}
}

// A follow with LimitBytes stops once that many bytes are sent, as a kubelet's
// does, whether the log already held them or the job writes them later.
func TestFollowStopsAtLimitBytes(t *testing.T) {
	for _, tt := range []struct {
		jobOut string // job.out, which the answer sends before the container's log
		limit  int
		want   string
	}{
		{limit: 3, want: "hel"},
		{limit: 8, want: "hello\nwo"},
		{jobOut: "JOB\n", limit: 8, want: "JOB\nhell"},
		{jobOut: "JOB\n", limit: 12, want: "JOB\nhello\nwo"},
	} {
		t.Run(strconv.Itoa(len(tt.jobOut))+"+"+strconv.Itoa(tt.limit), func(t *testing.T) {
			fastFollow(t)
			h, pod := followedPod(t, true, false)
			dir := memberDir(h.Config.DataRootFolder, string(pod.UID))
			if tt.jobOut != "" {
				if err := os.WriteFile(dir+"/job.out", []byte(tt.jobOut), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			reportStatus(string(pod.UID), v1.ContainerState{Running: &v1.ContainerStateRunning{}})
			f := followLogsWith(t, h, pod, testContainer, commonIL.ContainerLogOpts{Follow: true, LimitBytes: tt.limit})
			if err := os.WriteFile(dir+"/run-main.out", []byte(helloWorld), 0o600); err != nil {
				t.Fatal(err)
			}
			if !f.ended(followEndTimeout) {
				t.Fatal("the followed log did not stop at the limit")
			}
			if out := f.out.String(); out != tt.want {
				t.Fatalf("followed log = %q, want %q", out, tt.want)
			}
		})
	}
}

// A followed log is read and sent in chunks of at most followChunk bytes, also
// what the job appended at once, and all of it arrives.
func TestFollowReadsInChunks(t *testing.T) {
	fastFollow(t)
	saved := followChunk
	followChunk = 4
	t.Cleanup(func() { followChunk = saved })
	h, pod := followedPod(t, false, false)
	dir := memberDir(h.Config.DataRootFolder, string(pod.UID))
	reportStatus(string(pod.UID), v1.ContainerState{Running: &v1.ContainerStateRunning{}})
	f := followLogs(t, h, pod, testContainer)
	if err := os.WriteFile(dir+"/run-main.out", []byte(helloWorld), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-f.out.wrote:
	case <-time.After(followEndTimeout):
		t.Fatal("the followed log sent nothing")
	}
	if err := os.WriteFile(dir+"/run-main.status", []byte("0"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !f.ended(followEndTimeout) {
		t.Fatal("the followed log did not end with the container")
	}
	if out := f.out.String(); out != helloWorld {
		t.Fatalf("followed log = %q, want %q", out, helloWorld)
	}
	if n := f.out.MaxWrite(); n > 4 {
		t.Fatalf("a write of %d bytes, want at most followChunk (4)", n)
	}
}

// followedPod is a submitted pod whose job directory holds run-main.out ("hello")
// and run-main.status as asked.
func followedPod(t *testing.T, logFile, statusFile bool) (*SidecarHandler, *v1.Pod) {
	t.Helper()
	h, dataRoot, _ := newHandlerWithStubs(t, "7")
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: testNamespace, UID: types.UID("uid-follow")}}
	dir := memberDir(dataRoot, string(pod.UID))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	(*h.JIDs)[string(pod.UID)] = &JidStruct{JID: "7", PodUID: string(pod.UID), PodNamespace: pod.Namespace}
	if logFile {
		if err := os.WriteFile(dir+"/run-main.out", []byte("hello\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if statusFile {
		if err := os.WriteFile(dir+"/run-main.status", []byte("0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return h, pod
}

// /create writes WorkDir.path before the job exists, so that a follow of the
// log of a pod with its own work directory finds it also without a job.
func TestSubmitHandlerWritesWorkDirPathBeforeSbatch(t *testing.T) {
	dataRoot := t.TempDir() + "/"
	filesPath := dataRoot + metav1.NamespaceDefault + "-" + socketTestUID
	sbatch := filepath.Join(t.TempDir(), "sbatch")
	script := "#!/bin/sh\ntest -s " + filesPath + "/WorkDir.path || { echo 'no WorkDir.path' >&2; exit 1; }\necho 'Submitted batch job 42'\n"
	if err := os.WriteFile(sbatch, []byte(script), 0o755); err != nil { //nolint:gosec // a fake executable
		t.Fatal(err)
	}
	base := t.TempDir()
	data := commonIL.RetrievedPodData{Pod: v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: socketTestPod, Namespace: metav1.NamespaceDefault, UID: socketTestUID, Annotations: map[string]string{jobWorkDirAnnotation: base}},
		Spec:       v1.PodSpec{Containers: []v1.Container{{Name: testContainer, Image: busyboxImage}}},
	}}
	body, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	jids := map[string]*JidStruct{}
	h := &SidecarHandler{
		Config: SlurmConfig{Sbatchpath: sbatch, ContainerRuntime: singularityRuntime, SingularityPath: singularityRuntime, DataRootFolder: dataRoot},
		JIDs:   &jids,
		Ctx:    context.Background(),
	}
	rec := httptest.NewRecorder()
	h.SubmitHandler(rec, httptest.NewRequest(http.MethodPost, "/create", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("SubmitHandler() code = %d, body %q", rec.Code, rec.Body.String())
	}
	want := filepath.Join(base, metav1.NamespaceDefault+"-"+socketTestUID)
	if b, err := os.ReadFile(filesPath + "/WorkDir.path"); err != nil || string(b) != want {
		t.Errorf("WorkDir.path = %q, %v, want %q", b, err, want)
	}
}
