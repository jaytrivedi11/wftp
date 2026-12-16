# A Linux host with a desktop, to try remote desktop from another machine.
# For testing only: run it with deploy/linux-test/run.sh.
FROM debian:bookworm-slim
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
    ca-certificates dbus-x11 xvfb x11vnc x11-utils xfce4 xfce4-terminal mousepad adwaita-icon-theme \
    && rm -rf /var/lib/apt/lists/*
COPY wftp /usr/local/bin/wftp
COPY start.sh /usr/local/bin/start.sh
CMD ["sh", "/usr/local/bin/start.sh"]
