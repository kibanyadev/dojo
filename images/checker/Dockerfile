# The one-use checker (design 3.14, R73): sshd forces dojo-check for the runner's control key, and the disk's
# volumes arrive read-only under /evidence. Build from the repository root:
# docker build -f images/checker/Dockerfile .
ARG GO_IMAGE=golang:1.27.5-alpine3.24@sha256:73ccbb50bd7aee45389a12248d61e76f144a841429551fd6208201b535b09868

FROM ${GO_IMAGE} AS build-check
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/dojo-check ./cmd/dojo-check
COPY internal/exam/checks ./internal/exam/checks
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags='-s -w' -o /out/dojo-check ./cmd/dojo-check

# The lab's Ubuntu digest (images/lab/Dockerfile).
FROM ubuntu:24.04@sha256:562111b88caa79c71391c0c4d3c2114a7d5c35915c20561fd893cb1e07929e6b

ENV DEBIAN_FRONTEND=noninteractive

RUN apt-get update \
    && apt-get install -y --no-install-recommends openssh-server \
    && rm -rf /var/lib/apt/lists/* \
    # The image's own host keys are never used: the runner derives each checker's key (R12).
    && rm -f /etc/ssh/ssh_host_* \
    && mkdir -p /usr/local/lib/dojo /evidence/etc /evidence/var /evidence/srv /evidence/home /evidence/root /evidence/opt /evidence/usr/local

COPY --from=build-check /out/dojo-check /usr/local/bin/dojo-check
# The base sshd_config keeps only its Include: its AcceptEnv, sftp Subsystem, UsePAM and X11Forwarding lines go.
RUN printf 'Include /etc/ssh/sshd_config.d/*.conf\n' > /etc/ssh/sshd_config
COPY images/checker/dojo.conf /etc/ssh/sshd_config.d/dojo.conf

EXPOSE 22
CMD ["/usr/sbin/sshd", "-D", "-e"]
