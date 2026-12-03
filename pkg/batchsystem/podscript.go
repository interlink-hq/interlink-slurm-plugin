package batchsystem

import (
	"strings"

	"al.essio.dev/pkg/shellescape"
)

// BashContainerFunctions is the scheduler-independent part of a pod's job.sh.
// The caller sets workingPath to the directory for container logs and status
// files, emits commands with BashContainerCommand, then appends BashContainerWait.
// The helpers require Bash without errexit or nounset. Application statuses
// are written in launch order during BashContainerWait, not immediately on exit.
// The workingPath must not contain shell whitespace or glob characters, since
// the existing Bash helpers expand it unquoted in several places.
const BashContainerFunctions = `

####
# Functions
####

# Wait for 60 times 2s if the file exist. The file can be a directory or symlink or anything.
waitFileExist() {
  filePath="$1"
  printf "%s\n" "$(date -Is --utc) Checking if file exists: ${filePath} ..."
  i=1
  iMax=60
  while test "${i}" -le "${iMax}" ; do
	if test -e "${filePath}" ; then
	  printf "%s\n" "$(date -Is --utc) attempt ${i}/${iMax} file found ${filePath}"
	  break
	fi
    printf "%s\n" "$(date -Is --utc) attempt ${i}/${iMax} file not found ${filePath}"
	i=$((i + 1))
    sleep 2
  done
}

runInitCtn() {
  ctn="$1"
  shift
  printf "%s\n" "$(date -Is --utc) Running init container ${ctn}..."
  time ( "$@" ) &> ${workingPath}/init-${ctn}.out
  exitCode="$?"
  printf "%s\n" "${exitCode}" > ${workingPath}/init-${ctn}.status
  waitFileExist "${workingPath}/init-${ctn}.status"
  if test "${exitCode}" != 0 ; then
    printf "%s\n" "$(date -Is --utc) InitContainer ${ctn} failed with status ${exitCode}" >&2
    # InitContainers are fail-fast.
    exit "${exitCode}"
  fi
}

runCtn() {
  ctn="$1"
  shift
  # This subshell below is NOT POSIX shell compatible, it needs for example bash.
  time ( "$@" ) >> ${workingPath}/run-${ctn}.out 2>&1 &
  pid="$!"
  printf "%s\n" "$(date -Is --utc) Running in background ${ctn} pid ${pid}..."
  pidCtns="${pidCtns} ${pid}:${ctn}"
}

waitCtns() {
  # POSIX shell substring test below. Also, container name follows DNS pattern (hyphen alphanumeric, so no ":" inside)
  # pidCtn=12345:container-name-rfc-dns
  # ${pidCtn%:*} => 12345
  # ${pidCtn#*:} => container-name-rfc-dns
  for pidCtn in ${pidCtns} ; do
    pid="${pidCtn%:*}"
    ctn="${pidCtn#*:}"
    printf "%s\n" "$(date -Is --utc) Waiting for container ${ctn} pid ${pid}..."
    wait "${pid}"
    exitCode="$?"
    printf "%s\n" "${exitCode}" > "${workingPath}/run-${ctn}.status"
    printf "%s\n" "$(date -Is --utc) Container ${ctn} pid ${pid} ended with status ${exitCode}."
	waitFileExist "${workingPath}/run-${ctn}.status"
  done
  # Compatibility with jobScript, read the result of container .status files
  for filestatus in $(ls ${workingPath}/*.status 2>/dev/null) ; do
    exitCode=$(cat "$filestatus")
    test "${highestExitCode}" -lt "${exitCode}" && highestExitCode="${exitCode}"
  done
}

endScript() {
  printf "%s\n" "$(date -Is --utc) End of script, highest exit code ${highestExitCode}..."
  # Deprecated the sleep in favor of checking the status file with waitFileExist (see above).
  #printf "%s\n" "$(date -Is --utc) Sleeping 30s in case of..."
  # For some reason, the status files does not have the time for being written in some HPC, because slurm kills the job too soon.
  #sleep 30

  exit "${highestExitCode}"
}

####
# Main
####

highestExitCode=0

	`

// BashContainerWait waits for all application containers and exits with the
// highest recorded status. Init containers exit immediately on failure.
const BashContainerWait = "\nwaitCtns\nendScript\n\n"

// BashContainerCommand renders one init or application container invocation.
// runtime contains trusted, already-quoted shell words for a command and its
// arguments, not shell operators or assignment prefixes. Use an executable
// such as env or bash -c when those are needed. command and args are literal
// container arguments and are shell-quoted. name is a Kubernetes container
// name, which must be validated by the caller.
func BashContainerCommand(name string, init bool, runtime, command, args []string) string {
	var b strings.Builder
	if init {
		b.WriteString("runInitCtn ")
	} else {
		b.WriteString("runCtn ")
	}
	b.WriteString(name)
	b.WriteString(" ")
	b.WriteString(strings.Join(runtime, " "))
	for _, entry := range command {
		b.WriteString(" ")
		b.WriteString(shellescape.Quote(entry))
	}
	for _, entry := range args {
		b.WriteString(" ")
		b.WriteString(shellescape.Quote(entry))
	}
	return b.String()
}
