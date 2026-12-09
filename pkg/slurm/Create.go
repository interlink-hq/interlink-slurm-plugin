package slurm

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/containerd/containerd/log"

	commonIL "github.com/interlink-hq/interlink/pkg/interlink"
	"github.com/intertwin-eu/interlink-slurm-plugin/pkg/batchsystem"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	trace "go.opentelemetry.io/otel/trace"
	v1 "k8s.io/api/core/v1"
)

// SubmitHandler generates and submits a SLURM batch script according to provided data.
// 1 Pod = 1 Job. If a Pod has multiple containers, every container is a line with it's parameters in the SLURM script.
func (h *SidecarHandler) SubmitHandler(w http.ResponseWriter, r *http.Request) {
	start := time.Now().UnixMicro()
	tracer := otel.Tracer("interlink-API")
	spanCtx, span := tracer.Start(h.Ctx, "Create", trace.WithAttributes(
		attribute.Int64("start.timestamp", start),
	))
	defer span.End()
	defer commonIL.SetDurationSpan(start, span)

	log.G(h.Ctx).Info("Slurm Sidecar: received Submit call")
	statusCode := http.StatusOK
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		statusCode = http.StatusInternalServerError
		h.handleError(spanCtx, w, statusCode, err)
		return
	}

	var data commonIL.RetrievedPodData
	err = json.Unmarshal(bodyBytes, &data)
	if err != nil {
		h.handleError(spanCtx, w, http.StatusBadRequest, err)
		return
	}

	returnedJID, cerr := h.createPod(spanCtx, data)
	if cerr != nil {
		if !cerr.noReply {
			h.handleError(spanCtx, w, cerr.code, cerr.err)
		}
		return
	}

	returnedJIDBytes, err := json.Marshal(returnedJID)
	if err != nil {
		statusCode = http.StatusInternalServerError
		h.handleError(spanCtx, w, statusCode, err)
		return
	}

	w.WriteHeader(statusCode)

	commonIL.SetDurationSpan(start, span, commonIL.WithHTTPReturnCode(statusCode))

	w.Write(returnedJIDBytes)
}

// createError is a failed create: the HTTP status and error the handler answers
// with. noReply is set where SubmitHandler has always returned without writing.
type createError struct {
	code    int
	err     error
	noReply bool
}

// renderedPod is a pod whose directories, files and own job script are written:
// what submitting it alone, or as one rank of a gang, takes.
type renderedPod struct {
	scriptPath      string
	filesPath       string
	workDir         string
	runtimeCommands []ContainerCommand
	resourceLimits  ResourceLimits
	isDefaultCPU    bool
	isDefaultRAM    bool
	flavor          *FlavorResolution
}

// createPod renders the pod's job script and submits it as one job, or buffers
// the pod when it is a member of a group (isGangPod). A buffered member gets an
// empty PodJID until the last member of its group arrives.
func (h *SidecarHandler) createPod(spanCtx context.Context, data commonIL.RetrievedPodData) (CreateStruct, *createError) {
	span := trace.SpanFromContext(spanCtx)

	// Gang-scheduling branch: when the feature is enabled AND the pod names its
	// group, the pod is rendered as any other, then buffered instead of submitted;
	// only the arrival that completes the group submits ONE `sbatch --nodes=N` for
	// all of its members and back-fills every member's JID. A pod without the
	// group's keys (or with the feature off) takes the unchanged single-pod path.
	gang := isGangPod(h.Config, data.Pod.ObjectMeta)
	size := 0
	if gang {
		var err error
		if size, err = gangSizeFromMeta(data.Pod.ObjectMeta); err != nil {
			return CreateStruct{}, &createError{code: http.StatusBadRequest, err: err}
		}
		// The member is rendered under h.GangMu, after the sweep, as /createPodGroup
		// renders its pods: no sweep can then remove the files of a pod sent again
		// to a group that timed out while it is being rendered.
		h.GangMu.Lock()
		defer h.GangMu.Unlock()
		// A pod sent again once its group was submitted, also after a restart, gets
		// the group's job; its files belong to that job and are not rendered again.
		if jid := h.gangJobLocked(string(data.Pod.UID)); jid != "" {
			log.G(h.Ctx).Infof("Pod %s/%s was already submitted as gang job %s", data.Pod.Namespace, data.Pod.Name, jid)
			return CreateStruct{PodUID: string(data.Pod.UID), PodJID: jid}, nil
		}
		h.sweepGangsLocked(spanCtx)
	}

	rendered, cerr := h.renderPod(spanCtx, data, nil)
	if cerr != nil {
		return CreateStruct{}, cerr
	}
	filesPath, workDir, path := rendered.filesPath, rendered.workDir, rendered.scriptPath

	if gang {
		member := gangMemberFromCreate(data.Pod, filesPath, workDir, rendered.runtimeCommands, rendered.resourceLimits, rendered.isDefaultCPU, rendered.isDefaultRAM, rendered.flavor)
		member.Role = gangRoleFromMeta(data.Pod.ObjectMeta)
		member.JobScript = data.JobScript != ""
		gangJID, submitted, gerr := h.bufferGangMember(spanCtx, member, size)
		if gerr != nil {
			span.AddEvent("Failed to submit the gang SLURM Job")
			return CreateStruct{}, gerr
		}
		// Respond 200 either way:
		//   - not yet submitted -> empty PodJID; the pod stays Pending until Status
		//     sees this UID's JID appear.
		//   - submitted -> the shared gang JID for THIS pod; siblings reconcile via
		//     their own Status re-polls.
		if submitted {
			span.AddEvent("Gang SLURM Job successfully submitted with ID " + gangJID)
		} else {
			span.AddEvent("Gang member buffered, awaiting quorum")
		}
		return CreateStruct{PodUID: string(data.Pod.UID), PodJID: gangJID}, nil
	}

	out, err := SLURMBatchSubmit(h.Ctx, h.Config, path)
	if err != nil {
		span.AddEvent("Failed to submit the SLURM Job")
		os.RemoveAll(filesPath)
		if workDir != filesPath {
			os.RemoveAll(workDir)
		}
		return CreateStruct{}, submitFailure(err)
	}
	log.G(h.Ctx).Info(out)
	jid, err := handleJidAndPodUid(h.Ctx, data.Pod, h.JIDs, out, filesPath, workDir)
	if err != nil {
		os.RemoveAll(filesPath)
		if workDir != filesPath {
			os.RemoveAll(workDir)
		}
		podUID := string(data.Pod.UID)
		if h.JIDs != nil {
			if _, ok := (*h.JIDs)[podUID]; ok {
				if derr := deleteContainer(spanCtx, h.Config, podUID, h.JIDs, workDir); derr != nil {
					log.G(h.Ctx).Error(derr)
				}
			} else {
				log.G(h.Ctx).Info("Skipping deleteContainer cleanup because no JID was registered for pod UID " + podUID)
			}
		}
		return CreateStruct{}, &createError{code: http.StatusGatewayTimeout, err: err}
	}

	span.AddEvent("SLURM Job successfully submitted with ID " + jid)
	return CreateStruct{PodUID: string(data.Pod.UID), PodJID: jid}, nil
}

// renderPod writes the pod's directories, files and own job script. enrootEnv is
// the `enroot start --env` arguments of its containers (gangEnrootEnv). A failure
// removes what it wrote where SubmitHandler always did.
func (h *SidecarHandler) renderPod(spanCtx context.Context, data commonIL.RetrievedPodData, enrootEnv []string) (*renderedPod, *createError) {
	span := trace.SpanFromContext(spanCtx)
	fail := func(code int, err error) (*renderedPod, *createError) {
		return nil, &createError{code: code, err: err}
	}

	containers := data.Pod.Spec.InitContainers
	containers = append(containers, data.Pod.Spec.Containers...)
	metadata := data.Pod.ObjectMeta
	filesPath := h.Config.DataRootFolder + data.Pod.Namespace + "-" + string(data.Pod.UID)
	workDir := getJobWorkDir(h.Config, metadata.Annotations, data.Pod.Namespace, string(data.Pod.UID))
	socketDir := socketDirFor(h.Config.SocketDirRoot, string(data.Pod.UID))

	if err := os.MkdirAll(filesPath, 0o755); err != nil {
		return fail(http.StatusInternalServerError, err)
	}
	// Resolve flavor to apply default CPU and memory
	flavor, err := resolveFlavor(spanCtx, h.Config, metadata, data.Pod.Spec.Containers)
	if err != nil {
		log.G(h.Ctx).Error("Failed to resolve flavor: ", err)
		return fail(http.StatusInternalServerError, err)
	}

	var runtime_command_pod []ContainerCommand
	var resourceLimits ResourceLimits

	isDefaultCPU := true
	isDefaultRam := true

	cpuLimit := int64(0)
	memoryLimit := int64(0)

	for i, container := range containers {
		log.G(h.Ctx).Info("- Beginning script generation for container " + container.Name)

		image := ""

		cpuLimitFloat := container.Resources.Limits.Cpu().AsApproximateFloat64()
		// Value() rounds up to whole bytes. AsInt64() would return (0, false) for
		// fractional quantities such as "10307921510400m" (Kubeflow-style limits),
		// which used to be misread as "no memory limit set".
		memoryLimitFromContainer := container.Resources.Limits.Memory().Value()

		cpuLimitFromContainer := int64(math.Ceil(cpuLimitFloat))

		if cpuLimitFromContainer == 0 {
			// No CPU limit specified in container; a flavor default is applied after the loop
			if isDefaultCPU {
				cpuLimit = 1
			}
		} else {
			// Container specified CPU limit
			if cpuLimitFromContainer > cpuLimit {
				log.G(h.Ctx).Info("Setting CPU limit to " + strconv.FormatInt(cpuLimitFromContainer, 10))
				cpuLimit = cpuLimitFromContainer
			}
			isDefaultCPU = false
		}

		if memoryLimitFromContainer == 0 {
			// No memory limit specified in container; a flavor default is applied after the loop
			if isDefaultRam {
				memoryLimit = 1024 * 1024
			}
		} else {
			// Container specified memory limit
			if memoryLimitFromContainer > memoryLimit {
				log.G(h.Ctx).Info("Setting Memory limit to " + strconv.FormatInt(memoryLimitFromContainer, 10))
				memoryLimit = memoryLimitFromContainer
			}
			isDefaultRam = false
		}

		resourceLimits.CPU = cpuLimit
		resourceLimits.Memory = memoryLimit

		mounts, err := prepareMounts(spanCtx, h.Config, &data, &container, workDir)
		log.G(h.Ctx).Debug(mounts)
		if err != nil {
			os.RemoveAll(filesPath)
			return fail(http.StatusGatewayTimeout, err)
		}

		// prepareEnvs creates a file in the working directory, that must exist. This is created at prepareMounts.
		envs, err := prepareEnvs(spanCtx, h.Config, data, container, workDir)
		if err != nil {
			os.RemoveAll(filesPath)
			return fail(http.StatusInternalServerError, err)
		}
		image = prepareImage(spanCtx, h.Config, metadata, container.Image)
		commstr1 := prepareRuntimeCommand(h.Config, container, metadata)
		log.G(h.Ctx).Debug("-- Appending all commands together...")
		runtime_command := append(commstr1, envs...)
		switch h.Config.ContainerRuntime {
		case "singularity":
			runtime_command = append(runtime_command, mounts)
			runtime_command = append(runtime_command, image)
		case "enroot":
			containerName := container.Name + string(data.Pod.UID)
			runtime_command = append(runtime_command, mounts)
			runtime_command = append(runtime_command, containerName)
		}
		runtime_command = injectSocketDir(runtime_command, h.Config.ContainerRuntime, socketDir)

		isInit := false

		if i < len(data.Pod.Spec.InitContainers) {
			isInit = true
		}

		span.SetAttributes(
			attribute.String("job.container"+strconv.Itoa(i)+".name", container.Name),
			attribute.Bool("job.container"+strconv.Itoa(i)+".isinit", isInit),
			attribute.StringSlice("job.container"+strconv.Itoa(i)+".envs", envs),
			attribute.String("job.container"+strconv.Itoa(i)+".image", image),
			attribute.StringSlice("job.container"+strconv.Itoa(i)+".command", container.Command),
			attribute.StringSlice("job.container"+strconv.Itoa(i)+".args", container.Args),
		)

		// Process probes if enabled
		var readinessProbes, livenessProbes, startupProbes []ProbeCommand
		if h.Config.EnableProbes && !isInit {
			readinessProbes, livenessProbes, startupProbes = translateKubernetesProbes(spanCtx, container)
			if len(readinessProbes) > 0 || len(livenessProbes) > 0 || len(startupProbes) > 0 {
				log.G(h.Ctx).Info("-- Container " + container.Name + " has probes configured")
				span.SetAttributes(
					attribute.Int("job.container"+strconv.Itoa(i)+".readiness_probes", len(readinessProbes)),
					attribute.Int("job.container"+strconv.Itoa(i)+".liveness_probes", len(livenessProbes)),
					attribute.Int("job.container"+strconv.Itoa(i)+".startup_probes", len(startupProbes)),
				)
			}
		}

		// Translate preStop and postStart lifecycle hooks (init containers do not support lifecycle hooks)
		var preStopHook *LifecycleHookSpec
		var postStartHook *LifecycleHookSpec
		if !isInit && container.Lifecycle != nil {
			preStopHook = translateLifecycleHook(container.Lifecycle.PreStop)
			if preStopHook != nil {
				log.G(h.Ctx).Info("-- Container " + container.Name + " has a preStop lifecycle hook configured")
			}
			postStartHook = translateLifecycleHook(container.Lifecycle.PostStart)
			if postStartHook != nil {
				log.G(h.Ctx).Info("-- Container " + container.Name + " has a postStart lifecycle hook configured")
			}
		}

		runtime_command_pod = append(runtime_command_pod, ContainerCommand{
			runtimeCommand:   runtime_command,
			containerName:    container.Name,
			containerArgs:    batchsystem.ExpandContainerArgs(container.Args, container.Env),
			containerCommand: batchsystem.ExpandContainerArgs(container.Command, container.Env),
			isInitContainer:  isInit,
			readinessProbes:  readinessProbes,
			livenessProbes:   livenessProbes,
			startupProbes:    startupProbes,
			containerImage:   image,
			preStopHook:      preStopHook,
			postStartHook:    postStartHook,
			enrootEnv:        enrootEnv,
		})
	}

	// A flavor's CPUDefault and MemoryDefault size the job when no app container sets a limit
	// and the slurm-job.vk.io/flags annotation does not set --cpus-per-task or --mem. An app
	// container without a limit is not bounded by an init container's limit, so the job gets
	// the larger of the two.
	if !anyLimit(data.Pod.Spec.Containers, v1.ResourceCPU) && !annotationSetsFlag(metadata.Annotations, "--cpus-per-task") {
		if flavor != nil && flavor.CPUDefault > 0 {
			log.G(h.Ctx).Infof("No app container sets a CPU limit. Using flavor '%s' default: %d CPU", flavor.FlavorName, flavor.CPUDefault)
			resourceLimits.CPU = max(resourceLimits.CPU, flavor.CPUDefault)
			isDefaultCPU = false
		} else if isDefaultCPU {
			log.G(h.Ctx).Warning("No container sets a CPU limit. Only 1 CPU will be used")
		}
	}
	if !anyLimit(data.Pod.Spec.Containers, v1.ResourceMemory) && !annotationSetsFlag(metadata.Annotations, "--mem") {
		if flavor != nil && flavor.MemoryDefault > 0 {
			log.G(h.Ctx).Infof("No app container sets a memory limit. Using flavor '%s' default: %d bytes", flavor.FlavorName, flavor.MemoryDefault)
			resourceLimits.Memory = max(resourceLimits.Memory, flavor.MemoryDefault)
			isDefaultRam = false
		} else if isDefaultRam {
			log.G(h.Ctx).Warning("No container sets a memory limit. Only 1MB will be used")
		}
	}

	span.SetAttributes(
		attribute.Int64("job.limits.cpu", resourceLimits.CPU),
		attribute.Int64("job.limits.memory", resourceLimits.Memory),
	)

	var path string

	// If workDir differs from filesPath, ensure the working directory exists.
	if workDir != filesPath {
		if err = os.MkdirAll(workDir, os.ModePerm); err != nil {
			log.G(h.Ctx).Error("Failed to create job working directory: ", err)
			os.RemoveAll(filesPath)
			return fail(http.StatusInternalServerError, err)
		}
		// A follow of the pod's log finds the work directory through this file
		// also before the pod has a job, e.g. as a gang member still buffered.
		if err = os.WriteFile(filesPath+"/WorkDir.path", []byte(workDir), 0o600); err != nil {
			log.G(h.Ctx).Error("Can't write WorkDir.path: ", err)
			os.RemoveAll(filesPath)
			return fail(http.StatusInternalServerError, err)
		}
	}

	if data.JobScript == "" {
		log.G(h.Ctx).Info("-- No custom job script provided, generating one...")
		path, err = produceSLURMScript(spanCtx, h.Config, data.Pod, workDir, metadata, runtime_command_pod, resourceLimits, isDefaultCPU, isDefaultRam, flavor)
		if err != nil {
			log.G(h.Ctx).Error(err)
			os.RemoveAll(filesPath)
			if workDir != filesPath {
				os.RemoveAll(workDir)
			}
			return nil, &createError{err: err, noReply: true}
		}
	} else {

		pathFile, err := createFile(workDir + "/jobScript.sh")
		if err != nil {
			log.G(h.Ctx).Error("Unable to create file ", workDir, "/jobScript.sh")
			log.G(h.Ctx).Error(err)
			span.AddEvent("Failed to submit the SLURM Job")
			//os.RemoveAll(filesPath)
			return fail(http.StatusInternalServerError, err)
		}
		defer pathFile.Close()

		mode := os.FileMode(0770)

		// Change the file mode
		if err := os.Chmod(workDir+"/jobScript.sh", mode); err != nil {
			panic(err)
		}

		_, err = pathFile.Write([]byte(data.JobScript))
		if err != nil {
			log.G(h.Ctx).Error("Unable to write to file ", workDir, "/jobScript.sh")
			log.G(h.Ctx).Error(err)
			span.AddEvent("Failed to submit the SLURM Job")
			//os.RemoveAll(filesPath)
			return fail(http.StatusInternalServerError, err)
		}
		if err := closeJobFile(pathFile); err != nil {
			log.G(h.Ctx).Error("Unable to close file ", workDir, "/jobScript.sh: ", err)
			return fail(http.StatusInternalServerError, err)
		}
		runtime_command_pod := append([]ContainerCommand{}, ContainerCommand{
			runtimeCommand:   []string{pathFile.Name()},
			containerName:    "jobScript",
			containerArgs:    []string{},
			containerCommand: []string{},
			isInitContainer:  false,
			readinessProbes:  []ProbeCommand{},
			livenessProbes:   []ProbeCommand{},
			startupProbes:    []ProbeCommand{},
			containerImage:   "n/a",
		})

		path, err = produceSLURMScript(spanCtx, h.Config, data.Pod, workDir, metadata, runtime_command_pod, resourceLimits, isDefaultCPU, isDefaultRam, flavor)
		if err != nil {
			log.G(h.Ctx).Error(err)
			os.RemoveAll(filesPath)
			if workDir != filesPath {
				os.RemoveAll(workDir)
			}
			return nil, &createError{err: err, noReply: true}
		}
	}

	return &renderedPod{
		scriptPath:      path,
		filesPath:       filesPath,
		workDir:         workDir,
		runtimeCommands: runtime_command_pod,
		resourceLimits:  resourceLimits,
		isDefaultCPU:    isDefaultCPU,
		isDefaultRAM:    isDefaultRam,
		flavor:          flavor,
	}, nil
}

// anyLimit reports whether one of containers sets a limit on resource.
func anyLimit(containers []v1.Container, resource v1.ResourceName) bool {
	for _, c := range containers {
		if q, ok := c.Resources.Limits[resource]; ok && !q.IsZero() {
			return true
		}
	}
	return false
}

// annotationSetsFlag reports whether the slurm-job.vk.io/flags annotation sets flag.
func annotationSetsFlag(annotations map[string]string, flag string) bool {
	for _, f := range splitSlurmFlags(annotations["slurm-job.vk.io/flags"]) {
		if slurmFlagKey(f) == flag {
			return true
		}
	}
	return false
}
