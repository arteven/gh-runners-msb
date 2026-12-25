# PROBE for #62, throwaway: the Runner image with a stand-in run.sh that runs
# the real "job" named in its JIT config. Built by cacheprobe.yml.
ARG BASE
FROM ${BASE}
USER root
# What the steps need to unpack and parse; not measured.
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      git jq unzip xz-utils python3 python3-venv && rm -rf /var/lib/apt/lists/*
COPY --chown=runner:runner project /opt/probe/project
COPY --chmod=755 job.sh /opt/probe/job.sh
COPY --chmod=755 run.sh /home/runner/run.sh
USER runner
