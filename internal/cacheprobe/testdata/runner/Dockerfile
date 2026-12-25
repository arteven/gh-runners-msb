# PROBE for #62, throwaway: the Runner image with a stand-in run.sh that runs
# the real "job" named in its JIT config. Built by cache-probe.yml, which puts
# the code of the real actions in actions/.
ARG BASE
FROM ${BASE}
USER root
# What the probe itself needs to unpack and parse; not measured.
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      git jq unzip python3 python3-venv python3-yaml && rm -rf /var/lib/apt/lists/*
COPY --chown=runner:runner project /opt/probe/project
COPY --chown=runner:runner actions /opt/probe/actions
COPY --chmod=755 job.sh action.py trim.py /opt/probe/
COPY --chmod=755 run.sh /home/runner/run.sh
USER runner
