#!/usr/bin/env bash
# Smoke test against real images from Docker Hub (through a mirror by
# default). Needs root and network access. Usage: sudo scripts/smoke.sh [path/to/mcr]
set -euo pipefail

MCR=${1:-./bin/mcr}
export MCR_ROOT=${MCR_ROOT:-$(mktemp -d /tmp/mcr-smoke.XXXXXX)}
export MCR_REGISTRY_MIRROR=${MCR_REGISTRY_MIRROR:-mirror.gcr.io}
pass=0

check() {
  local name=$1 want=$2; shift 2
  local got
  got=$("$@" 2>&1) || true
  if [[ "$got" == *"$want"* ]]; then
    echo "ok   $name"
    pass=$((pass + 1))
  else
    echo "FAIL $name: wanted '$want', got:"
    echo "$got"
    exit 1
  fi
}

cleanup() {
  for id in $("$MCR" ps -a -q 2>/dev/null); do "$MCR" rm -f "$id" >/dev/null 2>&1 || true; done
  "$MCR" network prune >/dev/null 2>&1 || true
}
trap cleanup EXIT

"$MCR" pull alpine:3.20 >/dev/null
"$MCR" pull busybox:1.37 >/dev/null
check "images lists alpine"       "alpine"          "$MCR" images
check "alpine release"            "3.20"            "$MCR" run --rm alpine:3.20 cat /etc/alpine-release
check "pid 1"                     "pid=1"           "$MCR" run --rm alpine:3.20 sh -c 'echo pid=$$'
check "hostname"                  "smoke-host"      "$MCR" run --rm --hostname smoke-host busybox:1.37 hostname
check "loopback only"             "1: lo:"          "$MCR" run --rm busybox:1.37 ip -o link
check "exit code"                 "code=3"          bash -c "\"$MCR\" run --rm busybox:1.37 sh -c 'exit 3'; echo code=\$?"
if grep -qw memory "$(awk '$9 == "cgroup2" {print $5; exit}' /proc/self/mountinfo)/cgroup.controllers"; then
  check "memory.max"              "67108864"        "$MCR" run --rm -m 64m busybox:1.37 cat /sys/fs/cgroup/memory.max
  check "cpu.max"                 "25000 100000"    "$MCR" run --rm --cpus 0.25 busybox:1.37 cat /sys/fs/cgroup/cpu.max
  # tail buffers /dev/zero looking for a newline that never comes.
  check "OOM kill"                "code=137"        bash -c "\"$MCR\" run --rm -m 16m busybox:1.37 tail /dev/zero; echo code=\$?"
  "$MCR" run -d --name smoke-stats -m 64m --pids-limit 30 --cpus 0.5 busybox:1.37 sh -c 'while :; do :; done' >/dev/null
  check "stats memory limit"      "/ 64.0 MiB"      "$MCR" stats smoke-stats
  check "stats pids limit"        "/ 30"            "$MCR" stats smoke-stats
  "$MCR" stats --interval 1s      # shown in the log: CPU % held near 50 by cpu.max
  "$MCR" rm -f smoke-stats >/dev/null
elif [[ "${SMOKE_REQUIRE_CGROUPS:-0}" == 1 ]]; then
  echo "FAIL cgroup v2 memory controller unavailable"; exit 1
else
  echo "skip cgroup checks: no cgroup v2 memory controller here"
fi
check "non-root user"             "uid=65534"       "$MCR" run --rm -u nobody busybox:1.37 id
check "seccomp filter on"         "Seccomp:	2"       "$MCR" run --rm alpine:3.20 grep Seccomp: /proc/self/status
check "privileged mount"          "ok"              "$MCR" run --rm --privileged alpine:3.20 sh -c 'mount -t tmpfs tmpfs /mnt && echo ok'
check "userns maps root"          "65536"           "$MCR" run --rm --userns auto alpine:3.20 cat /proc/self/uid_map
check "userns keeps image owners" "root:shadow"     "$MCR" run --rm --userns auto alpine:3.20 stat -c %U:%G /etc/shadow
check "userns copy-up"            "ok"              "$MCR" run --rm --userns auto alpine:3.20 sh -c 'echo x >> /etc/motd && echo ok'
check "userns no host root"       "denied"          "$MCR" run --rm --userns auto -v /etc:/hostetc alpine:3.20 touch /hostetc/mcr-smoke
IDMAP_DIR=$(mktemp -d /tmp/mcr-smoke-idmap.XXXXXX)
echo hi > "$IDMAP_DIR/hello" && chown 1000:1000 "$IDMAP_DIR/hello"
check "idmap volume owners"       "0:0 1000:1000"   "$MCR" run --rm --userns auto -v "$IDMAP_DIR:/data:idmap" alpine:3.20 sh -c 'echo $(stat -c %u:%g /data /data/hello)'
check "idmap volume write"        "host:0:0"        bash -c "\"$MCR\" run --rm --userns auto -v \"$IDMAP_DIR:/data:idmap\" alpine:3.20 touch /data/new && stat -c host:%u:%g \"$IDMAP_DIR/new\""
check "idmap volume ro"           "Read-only"       "$MCR" run --rm --userns auto -v "$IDMAP_DIR:/data:ro,idmap" alpine:3.20 touch /data/x
rm -rf "$IDMAP_DIR"
# busybox sleep has no SIGTERM handler: as PID 1 the kernel drops the signal
# (stop waits for its timeout, then SIGKILL); under --init it is forwarded.
exit_code() { "$MCR" inspect "$1" | tr -d ' \n' | grep -o '"exitCode":[0-9]*'; }
"$MCR" run -d --name smoke-noinit busybox:1.37 sleep 60 >/dev/null
"$MCR" run -d --name smoke-init --init busybox:1.37 sleep 60 >/dev/null
check "pid 1 ignores SIGTERM"     '"exitCode":137'  bash -c "\"$MCR\" stop -t 1 smoke-noinit >/dev/null; $(declare -f exit_code); MCR=\"$MCR\" exit_code smoke-noinit"
check "--init forwards SIGTERM"   '"exitCode":143'  bash -c "\"$MCR\" stop -t 10 smoke-init >/dev/null; $(declare -f exit_code); MCR=\"$MCR\" exit_code smoke-init"
check "--init parent is pid 1"    "ppid=1"          "$MCR" run --rm --init busybox:1.37 sh -c 'echo ppid=$PPID'
check "run -t terminal"           "/dev/pts/0"      "$MCR" run --rm -t busybox:1.37 tty
check "run -t merges stderr"      "on-the-tty"      bash -c "\"$MCR\" run --rm -t busybox:1.37 sh -c 'echo on-the-tty >&2' 2>/dev/null"
check "run -it shell exit code"   "code=4"          bash -c "printf 'exit 4\\n' | \"$MCR\" run --rm -it busybox:1.37 sh >/dev/null; echo code=\$?"
"$MCR" run -d --name smoke-tty --userns auto busybox:1.37 sleep 60 >/dev/null
check "exec -t userns terminal"   "/dev/pts/0"      "$MCR" exec -t smoke-tty tty
"$MCR" rm -f smoke-tty >/dev/null
"$MCR" run -d --name smoke-uns --userns auto alpine:3.20 sleep 60 >/dev/null
check "userns exec"               "uid=0(root)"     "$MCR" exec smoke-uns id
check "userns exec same ns"       "same user:["     bash -c "a=\$(\"$MCR\" exec smoke-uns readlink /proc/1/ns/user); b=\$(\"$MCR\" exec smoke-uns readlink /proc/self/ns/user); [ \"\$a\" = \"\$b\" ] && echo same \$a"
"$MCR" rm -f smoke-uns >/dev/null
"$MCR" run -d --name smoke-bg alpine:3.20 sh -c 'echo hello-from-bg; sleep 60' >/dev/null
sleep 1
check "ps shows detached"         "smoke-bg"        "$MCR" ps
check "logs"                      "hello-from-bg"   "$MCR" logs smoke-bg
check "exec sees the container"   "3.20"            "$MCR" exec smoke-bg cat /etc/alpine-release
check "exec shares pid ns"        "sleep 60"        "$MCR" exec smoke-bg ps
check "exec exit code"            "code=5"          bash -c "\"$MCR\" exec smoke-bg sh -c 'exit 5'; echo code=\$?"
check "exec stdin"                "from-stdin"      bash -c "echo from-stdin | \"$MCR\" exec -i smoke-bg cat"
check "default caps"              "a80425fb"        "$MCR" exec smoke-bg grep CapBnd /proc/self/status
check "seccomp blocks mount"      "denied"          "$MCR" exec smoke-bg mount -t tmpfs tmpfs /mnt
check "rm -f"                     "smoke-bg"        "$MCR" rm -f smoke-bg
# Bridge networking (default bridge mcr0, 10.88.0.0/16).
check "bridge eth0"               "inet 10.88."     "$MCR" run --rm --net bridge busybox:1.37 ip -o -4 addr show eth0
check "bridge default route"      "default via 10.88.0.1" "$MCR" run --rm --net bridge busybox:1.37 ip route
check "bridge hosts file"         "smoke-net"       "$MCR" run --rm --net bridge --hostname smoke-net busybox:1.37 cat /etc/hosts
"$MCR" run -d --name smoke-web --net bridge -p 18080:80 -p 127.0.0.1:18081:80 busybox:1.37 \
  sh -c 'mkdir /www && echo hello-from-web > /www/index.html && httpd -f -p 80 -h /www' >/dev/null
sleep 1
web_ip=$("$MCR" inspect smoke-web | sed -n 's/.*"ip": "\(10\.88\.[0-9.]*\)".*/\1/p' | head -1)
check "ps shows ports"            "0.0.0.0:18080->80/tcp" "$MCR" ps
check "published port (loopback)" "hello-from-web"  curl -s -m 5 http://127.0.0.1:18080/
check "published port (host ip)"  "hello-from-web"  curl -s -m 5 http://10.88.0.1:18080/
check "port bound to 127.0.0.1"   "hello-from-web"  curl -s -m 5 http://127.0.0.1:18081/
check "container to container"    "hello-from-web"  "$MCR" run --rm --net bridge busybox:1.37 wget -qO- -T 5 "http://$web_ip/"
check "port conflict refused"     "already published" "$MCR" run --rm --net bridge -p 18080:80 busybox:1.37 true
check "userns + bridge"           "hello-from-web"  "$MCR" run --rm --userns auto --net bridge alpine:3.20 wget -qO- -T 5 "http://10.88.0.1:18080/"
check "network ls lease"          "$web_ip"         "$MCR" network ls
"$MCR" rm -f smoke-web >/dev/null
check "port freed after rm"       "code=7"          bash -c "curl -s -m 3 http://127.0.0.1:18080/; echo code=\$?"
# No host port given: one is picked from the ephemeral range at start.
"$MCR" run -d --name smoke-rand --net bridge -p 127.0.0.1::80 busybox:1.37 \
  sh -c 'mkdir /www && echo hello-from-rand > /www/index.html && httpd -f -p 80 -h /www' >/dev/null
sleep 1
rand_addr=$("$MCR" port smoke-rand 80)
check "picked host port"          "127.0.0.1:"      echo "$rand_addr"
check "picked port answers"       "hello-from-rand" curl -s -m 5 "http://$rand_addr/"
check "ps shows picked port"      "$rand_addr->80/tcp" "$MCR" ps
"$MCR" rm -f smoke-rand >/dev/null
if "$MCR" run --rm --net bridge alpine:3.20 wget -q -T 10 -O /dev/null http://example.com/ >/dev/null 2>&1; then
  check "egress via NAT + DNS"    "egress-ok"       "$MCR" run --rm --net bridge alpine:3.20 sh -c 'wget -q -T 10 -O /dev/null http://example.com/ && echo egress-ok'
elif [[ "${SMOKE_REQUIRE_EGRESS:-0}" == 1 ]]; then
  echo "FAIL egress from a bridge container"; "$MCR" run --rm --net bridge alpine:3.20 wget -T 10 -O /dev/null http://example.com/; exit 1
else
  echo "skip egress check: no direct internet access here"
fi
check "network prune"             "removed bridge mcr0" "$MCR" network prune
"$MCR" run --name smoke-done busybox:1.37 true >/dev/null
check "prune stopped container"   "smoke-done"      "$MCR" prune
echo "smoke: $pass checks passed"
