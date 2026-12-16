# The image every agent of this type runs: one kit, one image. It starts from a base that is a
# whole machine for a microsandbox VM (systemd as /sbin/init, Docker Engine, gh, the account
# agent with uid 1000, and the gateway's unit, hermes-gateway.service, not enabled: troupe
# enables it once the agent is set up). A real kit installs Hermes at this version here, and
# copies the seeds last so a seed edit rebuilds only those layers.
ARG HERMES_VERSION=0.22.2
FROM registry.example/kits/base:1.0.0
ARG HERMES_VERSION
USER root
# What troupe reads from the kit's files: the templates of an agent's own SOUL and .env, the
# Slack app manifest, the kit's tools (tools/seed-check.py, tools/setup.py) when it has any, and
# a copy of the seeds. troupe/ is not copied: kit label turns it into the image's label.
COPY templates/ /usr/share/troupe/
COPY slack-app-manifest.json /usr/share/troupe/
COPY files/home/.hermes/ /usr/share/troupe/seeds/
COPY --chown=1000:1000 files/home/ /home/agent/
RUN find /home/agent/.hermes -type d -exec chmod 700 {} + && find /home/agent/.hermes -type f -exec chmod 600 {} +
# Where Hermes keeps its state and what it may write, for every process of the VM.
ENV HERMES_HOME=/home/agent/.hermes \
    HERMES_WRITE_SAFE_ROOT=/home/agent/.hermes:/home/agent/workspace
# The gateway takes each service's variable from the VM's environment, where it holds a
# placeholder: name them here, as troupe/services.json does.
RUN install -d /etc/systemd/system/hermes-gateway.service.d \
 && printf '[Service]\nPassEnvironment=HERMES_HOME HERMES_WRITE_SAFE_ROOT MODEL_API_KEY SLACK_APP_TOKEN SLACK_BOT_TOKEN\n' \
      > /etc/systemd/system/hermes-gateway.service.d/kit.conf
LABEL org.opencontainers.image.version=1.0.0 org.host.hermes.version=${HERMES_VERSION}
USER agent
