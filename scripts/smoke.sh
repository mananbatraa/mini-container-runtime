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
echo "smoke: $pass checks passed"
