# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM golang:1.27.5-bookworm AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/cloud ./cmd/cloud && \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/lab ./cmd/lab && \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/storage-nfs ./cmd/storage-nfs && \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/portal ./cmd/portal

# Build the upstream CLI with patched dependencies isolated from the cloud module.
FROM --platform=$BUILDPLATFORM golang:1.27.5-bookworm AS kubectl-cli
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY tools/kubectl/go.mod tools/kubectl/go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY tools/kubectl/main.go ./
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -mod=readonly -trimpath \
    -ldflags="-s -w -X k8s.io/client-go/pkg/version.gitVersion=v1.37.3 -X k8s.io/component-base/version.gitVersion=v1.37.3" -o /out/kubectl .

FROM docker:29.10.2-cli AS docker-cli

FROM debian:bookworm-slim AS base
# Take the Debian release's current security fixes rather than freezing apt package versions.
# hadolint ignore=DL3008
RUN apt-get update && apt-get upgrade -y && apt-get install -y --no-install-recommends ca-certificates && \
    rm -rf /var/lib/apt/lists/* && mkdir -p /data /kube && chown 65532:65532 /data /kube
ENV KUBECONFIG=/kube/config HOME=/tmp USER=student
LABEL org.opencontainers.image.source="https://github.com/miciav/unimib-cloudlab"

FROM base AS cloud
# curl is used by the upstream minikube library for host connectivity checks.
# hadolint ignore=DL3008
RUN apt-get update && apt-get install -y --no-install-recommends curl libcap2-bin && rm -rf /var/lib/apt/lists/*
COPY --from=docker-cli /usr/local/bin/docker /usr/local/bin/docker
COPY --from=build /out/cloud /usr/local/bin/cloud
RUN setcap cap_dac_override+ep /usr/local/bin/cloud
USER 65532:65532
ENTRYPOINT ["cloud"]
CMD ["serve","--data-dir","/data"]

FROM --platform=$BUILDPLATFORM golang:1.27.5-bookworm AS tofu-provider
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
COPY internal ./internal
COPY tools/tofu-provider ./tools/tofu-provider
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux GOARCH=$TARGETARCH go -C tools/tofu-provider build -mod=readonly -trimpath \
    -ldflags="-s -w" -o /mirror/registry.opentofu.org/course/lab/0.1.0/linux_${TARGETARCH}/terraform-provider-lab_v0.1.0 .

FROM ghcr.io/opentofu/opentofu:1.13.11-minimal@sha256:e7cb7de7e0da44750e7023987ce7a9792c32965a538d21427dce33015fdb607e AS tofu-cli

FROM python:3.15-slim-bookworm AS lab
# hadolint ignore=DL3008
RUN apt-get update && apt-get upgrade -y && apt-get install -y --no-install-recommends nano openssh-client libnss-wrapper && \
    rm -rf /var/lib/apt/lists/* && pip install --no-cache-dir ansible-core==2.22.1 && \
    pip uninstall -y pip && \
    ln -s /usr/lib/*/libnss_wrapper.so /opt/libnss_wrapper.so
ENV KUBE_EDITOR=nano KUBECONFIG=/kube/config HOME=/tmp USER=student TF_CLI_CONFIG_FILE=/etc/course-tofurc
LABEL org.opencontainers.image.source="https://github.com/miciav/unimib-cloudlab"
COPY --from=tofu-provider /mirror /opt/course-providers
COPY --from=tofu-cli /usr/local/bin/tofu /usr/local/bin/tofu
COPY tools/tofu-provider/tofurc /etc/course-tofurc
COPY --chmod=755 scripts/lab-tool.sh /usr/local/bin/lab-tool
COPY --from=kubectl-cli /out/kubectl /usr/local/bin/kubectl
COPY --from=build /out/lab /usr/local/bin/lab
USER 65532:65532
ENTRYPOINT ["lab"]

FROM debian:bookworm-slim AS nfs
# hadolint ignore=DL3008
RUN apt-get update && apt-get upgrade -y && apt-get install -y --no-install-recommends nfs-ganesha nfs-ganesha-vfs rpcbind supervisor && \
    rm -rf /var/lib/apt/lists/* && mkdir -p /var/run/ganesha /export && chmod 0777 /export
COPY --from=build /out/storage-nfs /usr/local/bin/storage-nfs
COPY storage/supervisord.conf /etc/supervisor/conf.d/nfs.conf
LABEL org.opencontainers.image.source="https://github.com/miciav/unimib-cloudlab"
ENTRYPOINT ["/usr/bin/supervisord", "-n", "-c", "/etc/supervisor/conf.d/nfs.conf"]

FROM --platform=$BUILDPLATFORM node:26.15.0-bookworm-slim AS web-build
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY web/ ./
RUN npm run build

FROM base AS portal
COPY --from=build /out/portal /usr/local/bin/portal
COPY --from=web-build /src/web/dist /app/web
USER 65532:65532
ENTRYPOINT ["portal"]

# Keep the Docker-enabled Debian environment used by the instance catalog.
FROM gcr.io/k8s-minikube/kicbase:v0.0.51 AS instance-debian
# hadolint ignore=DL3008
RUN apt-get update -o Dir::Etc::sourcelist=sources.list.d/debian.sources -o Dir::Etc::sourceparts=- && \
    DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends cloud-init && \
    rm -rf /var/lib/apt/lists/* /usr/sbin/policy-rc.d && \
    mkdir -p /etc/cloud/cloudlab-seed && \
    printf 'locale: C.UTF-8\nsystem_info:\n  default_user:\n    name: docker\n' > /etc/cloud/cloud.cfg.d/90-lab-user.cfg

# A clean Ubuntu LTS for standalone instances: students install Docker themselves.
FROM ubuntu:26.04 AS instance-ubuntu
ENV DEBIAN_FRONTEND=noninteractive
# Take the release's current security fixes rather than freezing apt package versions.
# policy-rc.d keeps apt from starting installed services, which a student machine must do.
# Host keys are removed in the installing layer, so no image layer carries them; each
# instance generates its own at boot (Ubuntu only does it on a first boot, which never
# happens in a container), and sshd starts at boot instead of on first connection.
# The base image ships /usr/bin/pebble outside dpkg, so apt never patches it; instances boot
# systemd and never run it.
# hadolint ignore=DL3008
RUN apt-get update && apt-get upgrade -y && \
    apt-get install -y --no-install-recommends cloud-init systemd systemd-sysv libpam-systemd dbus openssh-server sudo ca-certificates \
        curl wget nano vim-tiny less iputils-ping iproute2 git gnupg lsb-release && \
    rm -rf /var/lib/apt/lists/* /usr/sbin/policy-rc.d /etc/ssh/ssh_host_* /usr/bin/pebble && \
    echo 'ubuntu ALL=(ALL) NOPASSWD:ALL' > /etc/sudoers.d/90-ubuntu && chmod 0440 /etc/sudoers.d/90-ubuntu && \
    mkdir -p /etc/cloud/cloudlab-seed && echo "policy: disabled" > /etc/cloud/ds-identify.cfg && \
    : > /etc/machine-id && \
    systemctl mask systemd-binfmt.service && systemctl disable ssh.socket && systemctl enable ssh.service && \
    mkdir -p /etc/systemd/system/ssh.service.d && \
    printf '[Service]\nExecStartPre=\nExecStartPre=/usr/bin/ssh-keygen -A\nExecStartPre=/usr/sbin/sshd -t\n' > /etc/systemd/system/ssh.service.d/10-host-keys.conf
LABEL org.opencontainers.image.source="https://github.com/miciav/unimib-cloudlab"
STOPSIGNAL SIGRTMIN+3
CMD ["/sbin/init"]
