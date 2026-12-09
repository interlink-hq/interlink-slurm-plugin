# Change tag to switch Slurm version
ARG SLURM_TAG=25.11-ubuntu24.04

FROM golang:1.27 AS build-stage

WORKDIR /app

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -o bin/interlink-batch-sidecar cmd/main.go

# Copy sackd from the Slinky sackd image (not included in slurmd)
FROM ghcr.io/slinkyproject/sackd:${SLURM_TAG} AS sackd-source

# Copy slurmctld from the Slinky slurmctld image (not included in slurmd)
FROM ghcr.io/slinkyproject/slurmctld:${SLURM_TAG} AS slurmctld-source

# Base on official Slinky slurmd image
FROM ghcr.io/slinkyproject/slurmd:${SLURM_TAG}

ENV DEBIAN_FRONTEND=noninteractive

# Install runtime dependencies + Apptainer. The PPA's signing key is in the repo, so
# the build does not call the Launchpad API (add-apt-repository), which times out.
COPY docker/apptainer-ppa.asc /etc/apt/keyrings/apptainer-ppa.asc
RUN apt-get -o Acquire::Retries=10 update \
  && apt-get -o Acquire::Retries=10 install -y --no-install-recommends \
    sshpass slirp4netns iproute2 curl ca-certificates \
  && echo "deb [signed-by=/etc/apt/keyrings/apptainer-ppa.asc] https://ppa.launchpadcontent.net/apptainer/ppa/ubuntu $(. /etc/os-release && echo "$VERSION_CODENAME") main" \
    > /etc/apt/sources.list.d/apptainer-ppa.list \
  && apt-get -o Acquire::Retries=10 update \
  && apt-get -o Acquire::Retries=10 install -y --no-install-recommends apptainer \
  && update-ca-certificates \
  && rm -rf /var/lib/apt/lists/*

# Copy sackd binary (auth daemon for auth/slurm)
COPY --from=sackd-source /usr/sbin/sackd /usr/sbin/sackd

# Copy slurmctld binary (controller daemon, not included in slurmd image)
COPY --from=slurmctld-source /usr/sbin/slurmctld /usr/sbin/slurmctld

# Slurm directories
RUN mkdir -p /var/spool/slurmctld /var/spool/slurmd /var/log/slurm /etc/slurm /var/lib/slurm/slurmctld

# Slurm configuration
COPY docker/slurm.conf /etc/slurm/slurm.conf
COPY docker/cgroup.conf /etc/slurm/cgroup.conf

# Startup configuration
COPY docker/startup.sh /etc/startup.sh
RUN chmod 555 /etc/startup.sh

WORKDIR /root

COPY --from=build-stage /app/bin/interlink-batch-sidecar /sidecar/interlink-batch-sidecar

ENV SLURMCONFIGPATH=/root/SlurmConfig.yaml
ENV BATCH_SYSTEM=slurm

RUN mkdir -p /cvmfs/grid.cern.ch/etc/grid-security

ENTRYPOINT ["/bin/sh", "-c", "/etc/startup.sh && SHARED_FS=true /sidecar/interlink-batch-sidecar "]
