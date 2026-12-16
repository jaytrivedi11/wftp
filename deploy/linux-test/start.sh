#!/bin/sh
set -e
export DISPLAY=:1
Xvfb :1 -screen 0 1280x800x24 -nolisten tcp &
until xdpyinfo >/dev/null 2>&1; do sleep 0.2; done
dbus-launch --exit-with-session startxfce4 >/tmp/xfce.log 2>&1 &
# Only this machine can reach the VNC server; wftp carries it to you.
x11vnc -display :1 -localhost -rfbport 5900 -forever -shared -nopw -quiet >/tmp/vnc.log 2>&1 &
mkdir -p /root/share && echo "hello from Linux" > /root/share/hello.txt
exec wftp start --foreground --signal "$SIGNAL" /root/share
