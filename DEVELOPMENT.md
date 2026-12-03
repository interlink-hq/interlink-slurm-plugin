# Development guide for a new batch system

This guide describes how to add a backend for a new scheduler (for example,
PBS or LSF) to the plugin. The goal is to share common pod behavior without
obscuring scheduler-specific differences in submission, allocation, and
monitoring.

## SDK and backend boundaries

The `pkg/batchsystem` package provides per-operation HTTP interfaces and
reusable utilities. The backend translates InterLink requests into scheduler
operations and implements the corresponding handlers:

| Interface | Endpoint |
| --- | --- |
| `batchsystem.Creator` | `/create` |
| `batchsystem.PodGroupCreator` | `/createPodGroup` |
| `batchsystem.Deleter` | `/delete` |
| `batchsystem.StatusProvider` | `/status` |
| `batchsystem.LogProvider` | `/getLogs` |
| `batchsystem.SystemInfoProvider` | `/system-info` |
| `batchsystem.Initializer` | backend initialization |

`batchsystem.Operations` combines the HTTP handlers, and
`batchsystem.Backend` adds initialization. `batchsystem.System` is the
previous interface, requiring `Initialize` and `RegisterRoutes`. To register a
backend built from per-operation handlers, use `batchsystem.RegisterRoutes` or
the individual registration functions.

A backend should retain its scheduler-specific responsibilities:

- job submission and cancellation, and interpreting command responses;
- translating CPU, memory, GPU, queues, partitions, and constraints;
- identifying nodes and updating status from scheduler data;
- multi-node allocation semantics and any pod-group behavior.

Per-operation registration does not require moving this logic into the SDK.
The `/createPodGroup` route handles creation of a complete group in one
request, while `/create` can receive members one at a time. A backend that
does not support pod-group creation should report that explicitly rather than
simulate an atomic submission.

## Shared utilities

### Kubernetes commands and arguments

`batchsystem.ExpandContainerArgs(args, env)` applies Kubernetes `$(VAR)` and
`$$` substitution to `command` and `args`. Unresolved variable references are
left unchanged. `ValueFrom` values must already have been resolved by the
caller.

### Container environment

`batchsystem.VisitContainerEnvironment(data, container, warn, visit)` visits
`envFrom` variables (Secrets and ConfigMaps) in their declared order, followed
by `env` variables. This preserves Kubernetes precedence: an explicit `env`
entry can override a variable with the same name from `envFrom`. The backend
provides `visit` to encode and write each entry in the format required by the
runtime; use `warn` to receive warnings about missing optional sources or
unavailable data. Errors from required sources and the callback are returned.

### Bash scripts for containers

For a backend based on Bash scripts, `batchsystem.BashContainerFunctions`
defines the common container lifecycle, `BashContainerCommand` composes the
command, and `BashContainerWait` waits for processes and determines the
aggregate exit status. Set `workingPath` before using these fragments.

These helpers require Bash without `errexit` or `nounset`; they write
application status files while waiting, in launch order. The working path must
not contain whitespace or glob characters. Validate container names. Runtime
tokens passed to `BashContainerCommand` must be trusted, already-quoted shell
words, not operators or assignments; use an executable such as `env` or
`bash -c` when those are needed. Kubernetes `command` and `args` values are
quoted as literal arguments.

Status files produced by these helpers can be read with
`batchsystem.ReadContainerExitCode(path, containerName)`. If no file is
present, the function returns `found=false` without creating one.

The helpers do not generate scheduler directives, submit jobs, or implement
gang allocations; those responsibilities remain in the backend.

## Integration and verification

1. Implement `Initialize(context.Context)` to prepare directories, persistence,
   and shared resources. Return initialization errors to the caller.
2. Implement handlers for the supported operations and register routes with
   `batchsystem.RegisterCreate`, `RegisterStatus`, `RegisterDelete`, and any
   other required functions. Use `batchsystem.RegisterRoutes` when the backend
   implements all `Operations` interfaces.
3. Keep job state and identifiers in the backend. Ensure create, status, logs,
   and delete use the same persistent mapping, including across restarts.
4. Add unit tests for every supported route, including submission failures,
   completed-job status, missing logs, and repeated requests. For pod groups,
   verify that a complete request results in one allocation and that
   incremental `/create` requests do not submit before the quorum is reached.
5. Verify the backend with:

   ```bash
   go test ./pkg/batchsystem ./pkg/<new-backend>
   go test ./...
   go build ./...
   go vet ./...
   ```

`cmd/main.go` requires `BATCH_SYSTEM` to be set to `slurm`, `htcondor`, or
`pbs`; there is no implicit provider default. All backends implement the same
HTTP lifecycle and route registration contract, while scheduler-specific
configuration and behavior stay in their respective packages. A new backend
must be wired into the entrypoint and documentation.
