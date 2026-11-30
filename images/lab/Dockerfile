# The hosted lab machine (design 3.11): the same Ubuntu LTS as the local Lima labs, systemd as PID 1.
# The runner uploads host_ed25519, control.pub and learner.pub into /usr/local/lib/dojo/ before start.
FROM ubuntu:24.04@sha256:562111b88caa79c71391c0c4d3c2114a7d5c35915c20561fd893cb1e07929e6b

ENV DEBIAN_FRONTEND=noninteractive

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        systemd systemd-sysv dbus openssh-server sudo logrotate cron rsyslog \
        vim-tiny less nano procps iproute2 \
    && rm -rf /var/lib/apt/lists/* \
    # The image's own host keys are never used: the runner derives each machine's key.
    && rm -f /etc/ssh/ssh_host_* \
    && mkdir -p /usr/local/lib/dojo \
    # sshd listens from ssh.service, not from socket activation, so the pinned key is read at start.
    && systemctl disable ssh.socket \
    && systemctl enable ssh.service cron.service rsyslog.service \
    # No kernel log in a container: imklog would fail and leave the machine degraded.
    && sed -i 's/^module(load="imklog"/#&/' /etc/rsyslog.conf

# Units that need hardware or a VM and only add failures in a container.
RUN systemctl mask systemd-udevd.service systemd-udev-trigger.service systemd-remount-fs.service getty.target console-getty.service

COPY dojo.conf /etc/ssh/sshd_config.d/dojo.conf

STOPSIGNAL SIGRTMIN+3
ENV container=docker
CMD ["/sbin/init"]
