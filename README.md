# mcr: a minimal container runtime in Go

[![CI](https://github.com/mananbatraa/mini-container-runtime/actions/workflows/ci.yml/badge.svg)](https://github.com/mananbatraa/mini-container-runtime/actions/workflows/ci.yml)

`mcr` pulls OCI images straight from a registry and runs them as Linux
containers: new PID, mount, UTS, IPC, network and cgroup namespaces, an
overlayfs root built from the image layers, `pivot_root` into it, and cgroup v2
limits on memory, CPU and process count. There's no Docker, containerd or runc
underneath. Everything from the registry protocol up to `execve` is in this
repository, in about 5,000 lines of Go (plus 2,700 lines of tests). The only
dependencies outside the standard library are `golang.org/x/sys` and a zstd
decoder.

```console
$ sudo mcr run --rm -m 64m --cpus 0.5 --hostname demo alpine:3.20 sh -c 'echo pid=$$ host=$(hostname); cat /sys/fs/cgroup/memory.max; ip -o link'
Unable to find image 'alpine:3.20' locally
alpine:3.20: resolved to c64c687cbea9 (1 layers)
  08bc4e534116: pulled 3.5 MiB
pid=1 host=demo
67108864
1: lo: <LOOPBACK,UP,LOWER_UP> mtu 65536 qdisc noqueue state UNKNOWN qlen 1000

$ sudo mcr run -d --name web alpine:3.20 sh -c 'while true; do date; sleep 5; done'
2d95b19da18d1fe607fce5d1ec63b973744afb33b8bef76b15657bac47f59a5f
$ sudo mcr ps
CONTAINER ID   IMAGE         COMMAND                            CREATED       STATUS   PID     MEMORY      NAMES
2d95b19da18d   alpine:3.20   "sh -c while true; do date; ..."   seconds ago   Up 3s    20528   312.0 KiB   web
$ sudo mcr stop web && sudo mcr rm web
```

## Features

| Area | What it does |
| --- | --- |
| Image pull | Distribution API client with anonymous bearer-token auth, multi-arch index resolution for the host platform, retries with backoff, Docker Hub mirror support (`MCR_REGISTRY_MIRROR`) |
| Integrity | Every manifest, config and layer is checked against its sha256 digest and size, and each layer's **uncompressed** stream is checked against the config's `diff_id` while it is unpacked |
| Layer store | One unpacked directory per diff ID, shared between images. Layers are unpacked in a staging dir and renamed in atomically, so concurrent pulls are safe. gzip, zstd and plain tar layers are supported |
| Safe unpacking | `..`, absolute paths, symlink and hardlink tricks can't write outside the layer directory (symlinks are resolved with the layer as `/`). Whiteouts become overlayfs 0/0 char devices and `trusted.overlay.opaque` xattrs |
| Namespaces | PID, mount, UTS, IPC, network (`--net none`, the default, gives a fresh namespace with loopback up; `--net host` shares the host's) and cgroup |
| Root filesystem | overlayfs (image layers read-only, a writable upper dir per container) mounted inside the container's own mount namespace, then `pivot_root(".", ".")`. `--read-only` and `-v host:ctr[:ro]` bind mounts are supported |
| /proc, /dev, /sys | Fresh procfs, tmpfs `/dev` with the standard device nodes, private devpts, `/dev/shm`, read-only sysfs and cgroupfs. Docker's masked and read-only `/proc` paths are applied |
| cgroups v2 | `-m`, `--cpus`, `--pids-limit` write `memory.max` (swap off), `cpu.max` and `pids.max`. The init process is born inside its cgroup via `clone3(CLONE_INTO_CGROUP)`, so it never runs unlimited. OOM kills are recorded and shown by `ps -a` |
| Users | `-u name`, `-u uid:gid` and the image's `User` are resolved against the image's `/etc/passwd` and `/etc/group`, including supplementary groups |
| Lifecycle | `run` (foreground with signal forwarding, or `-d` under a monitor process), `ps`, `stop` (SIGTERM, then SIGKILL after `-t`), `kill`, `rm [-f]`, `logs`, `inspect`, `--rm` |
| State | JSON config and state per container, written atomically under `flock`. A pid is only treated as alive if its `/proc/<pid>/stat` start time matches, which guards against pid reuse |

## Architecture

```mermaid
flowchart LR
  subgraph CLI["mcr (host)"]
    cli[cli] --> rt[container.Runtime]
    cli --> img[image.Store]
    img --> reg[registry.Client]
    img --> arc[archive.Unpack]
    rt --> cg[cgroups.Manager]
    rt --> cs[container.Store]
  end
  reg -- "HTTPS: token, manifests, blobs" --> R[(OCI registry)]
  arc --> L[("layers/&lt;diffID&gt;/diff")]
  cg --> CG[("/sys/fs/cgroup/mcr/&lt;id&gt;")]
  cs --> S[("containers/&lt;id&gt;/config.json, state.json, upper/, work/")]
  rt -- "clone3(NEWPID|NEWNS|NEWUTS|NEWIPC|NEWNET|NEWCGROUP, INTO_CGROUP)" --> init
  subgraph C["new namespaces"]
    init["mcr __init (PID 1)"] -- "execve" --> app[user command]
  end
  L -. lowerdir .-> init
```

Starting a container, step by step:

```mermaid
sequenceDiagram
  participant P as mcr run (parent)
  participant K as kernel
  participant I as mcr __init (PID 1 in container)
  P->>P: resolve image (pull if missing)
  P->>K: mkdir /sys/fs/cgroup/mcr/<id>, write memory.max / cpu.max / pids.max
  P->>K: clone3(new namespaces, CLONE_INTO_CGROUP) /proc/self/exe __init
  P->>I: config JSON on fd 3, then close
  I->>K: make / rprivate, mount overlay (lower=layers, upper, work)
  I->>K: mount proc, /dev tmpfs + mknod, devpts, shm, sysfs, cgroup2, bind mounts
  I->>K: pivot_root(".", "."), umount2(".", MNT_DETACH)
  I->>K: mask /proc paths, sethostname, bring lo up
  I->>I: resolve user from /etc/passwd, setgroups/setresgid/setresuid
  I->>K: execve(command), which closes fd 4 (CLOEXEC)
  K-->>P: EOF on the error pipe means the exec succeeded
  P->>P: record running state (pid + start time), wait, record exit code, remove cgroup
```

If any setup step fails, init writes `{"step": ..., "message": ...}` to the
error pipe (fd 4) instead, and the parent reports it, e.g.
`container init: exec: "/bin/nope": executable file not found in $PATH`, with
exit code 127.

### Package layout

| Package | Responsibility |
| --- | --- |
| `cmd/mcr` | Entry point. If `argv[1]` is `__init` it becomes the container's init before anything else runs |
| `internal/cli` | Command parsing and output (`run`, `ps`, `images`, ...) |
| `internal/reference` | Image reference parsing and Docker-style normalisation |
| `internal/registry` | Distribution API client, plus `registrytest`, an in-memory registry and image builder for tests |
| `internal/digest`, `internal/oci` | sha256 digests and a streaming verifier; OCI/Docker manifest and config types |
| `internal/archive` | Hardened tar unpacking, whiteout handling, `SecureJoin` |
| `internal/image` | On-disk image store: pull, layer dedup, refs, removal with layer GC |
| `internal/overlay` | overlayfs mount options and mount/unmount |
| `internal/cgroups` | cgroup v2 limits, stats, kill and cleanup |
| `internal/initproc` | Everything that runs inside the new namespaces before `execve` |
| `internal/container` | Container config/state store, start/wait/stop/remove, the detached-mode monitor |
| `internal/procfs`, `internal/fsutil`, `internal/units`, `internal/netutil` | mountinfo/stat parsing, atomic JSON + flock, size parsing, `lo` up via ioctl |
| `test/probe` | Static Go binary baked into the integration-test image; each subcommand reports one fact (pid, hostname, interfaces, ...) |
| `test/integration` | Runs the real binary as root against an in-process registry |

## Usage

```text
mcr [--root DIR] COMMAND [ARGS...]

  pull [--platform os/arch] IMAGE
  images [-q]
  rmi IMAGE...
  run [OPTIONS] IMAGE [COMMAND [ARG...]]
      --name NAME          -d (detach)            --rm
      -e KEY[=VALUE]       -w DIR                 -u USER[:GROUP]
      --hostname NAME      --net none|host        --entrypoint CMD
      -m 256m              --cpus 0.5             --pids-limit 100
      -v /host:/ctr[:ro]   --read-only            --pull missing|always|never
  ps [-a] [-q]
  stop [-t SECONDS] CONTAINER...
  kill [-s SIGNAL] CONTAINER...
  rm [-f] CONTAINER...
  logs CONTAINER
  inspect CONTAINER
```

| Variable | Default | Meaning |
| --- | --- | --- |
| `MCR_ROOT` | `/var/lib/mcr` | State directory: `images.json`, `layers/`, `blobs/`, `containers/` |
| `MCR_CGROUP_ROOT` | found in `/proc/self/mountinfo` | cgroup2 mount to use |
| `MCR_REGISTRY_MIRROR` | (none) | Host that serves `docker.io` pulls, e.g. `mirror.gcr.io` |
| `MCR_INSECURE_REGISTRIES` | (none) | Comma-separated hosts reached over plain HTTP (loopback always is) |

Containers are referenced by name, full ID or a unique ID prefix.

## Build and run

Requirements: Linux 5.7+ (for `clone3` with `CLONE_INTO_CGROUP`), root, Go
1.26 to build, and the cgroup v2 unified hierarchy if you want resource limits.

```bash
make build                      # bin/mcr (static, CGO_ENABLED=0)
sudo ./bin/mcr run --rm alpine:3.20 echo hello
make test                       # unit tests as a normal user (privileged cases skip)
make test-root                  # everything, including the integration suite, as root
make smoke                      # real alpine/busybox images from Docker Hub via mirror.gcr.io
make lint                       # golangci-lint v2
```

## Testing

| Suite | Runs as | What it covers |
| --- | --- | --- |
| Unit (`internal/...`) | any user, `-race` | Reference parsing, auth challenges, registry client against `registrytest` (token flow, index platform selection, digest/size/diff ID mismatches, retries), hostile tar layers (`..`, absolute paths, symlink chains, hardlinks out of root), whiteouts in both modes, image store (layer sharing, concurrent pulls, tag moves, removal with layer GC), cgroup files against a fake hierarchy, user resolution, CLI flag parsing |
| Integration (`test/integration`) | root | The real binary against an in-process registry serving an image built around `test/probe`: PID 1, hostname, mount isolation, loopback-only network, `--net host`, layers and whiteouts, overlay copy-on-write isolation, env/workdir/user/entrypoint, `--read-only`, bind mounts, `/dev` and masked `/proc` paths, init error reporting, detached lifecycle, graceful stop, SIGKILL escalation, `rm -f` cleanup, `--rm`, unique names, `rmi`, cgroup namespace, cgroup limits, pids limit enforcement, OOM kill |
| Smoke (`scripts/smoke.sh`) | root | Real `alpine` and `busybox` images from Docker Hub |

CI runs the unit tests unprivileged, then **every** test as root on an
Ubuntu 24.04 runner (cgroup v2) with `MCR_REQUIRE_INTEGRATION=1` and
`MCR_REQUIRE_CGROUPS=1`. With those set, a missing privilege fails the run
instead of skipping, and the job also fails if any test reports `SKIP`.

## Design decisions

- **Registry client written from scratch.** The distribution protocol is a
  handful of endpoints, and writing it out is what this project is about:
  `WWW-Authenticate` parsing, scope-cached tokens, manifest lists, and digest
  verification on every byte. Authorization headers aren't sent on to blob
  redirects (CDNs), and signed URLs are redacted from error messages.
- **Verify the diff ID, not just the blob digest.** The compressed digest
  only proves the bytes the registry sent. The image config pins the
  *uncompressed* layer, so the unpacker hashes the decompressed stream as it
  extracts and refuses a layer whose content differs from what the config
  says.
- **Layers keyed by diff ID.** The same layer compressed differently (gzip vs
  zstd, other gzip levels) is still unpacked only once.
- **The overlay is mounted inside the container's mount namespace.** When
  the container's last process exits, the namespace and the mount go with it.
  A crashed monitor can't leak mounts on the host, and `rm` needs no unmount.
- **`clone3(CLONE_INTO_CGROUP)`** instead of "start, then write the pid to
  `cgroup.procs`". Otherwise the process runs briefly with no limits, and
  anything it forks in that window escapes accounting.
- **The init error pipe uses `O_CLOEXEC`.** A successful `execve` closes it,
  so EOF means the user's program is running. Any bytes on it are a
  structured setup error. No sleeps, no polling.
- **`pivot_root(".", ".")`** (the runc trick) stacks the old root under the
  new one and detaches it, so no `.oldroot` directory has to be created
  inside the image.
- **Pid identity is pid plus start time.** `ps` and `stop` check the start
  time in `/proc/<pid>/stat` against the recorded one, so a recycled pid is
  never mistaken for the container.
- **Detached containers get a monitor process** (`mcr __shim`, in its own
  session) that owns the container's pid, waits for it and records the exit
  code, the OOM flag and `--rm` cleanup. If the monitor dies, `stop`/`rm`
  still work through the cgroup (`cgroup.kill`) and record the exit.
- **Hermetic integration tests.** The test image is built in memory around a
  static Go probe binary and served by `registrytest`, so the privileged
  suite needs no network and no distro image, and runs in about 3 seconds.

## Benchmarks

Measured on the development sandbox (Linux 6.18, 2 vCPU). Median and p95 over
30 runs of `mcr run --rm alpine:3.20 true`, image already pulled:

| Operation | p50 | p95 |
| --- | --- | --- |
| `run --rm alpine true` (own network namespace) | 14.7 ms | 16.1 ms |
| `run --rm --net host alpine true` | 14.8 ms | 16.3 ms |
| host `/bin/true`, for reference | 1.3 ms | |
| `pull python:3.13-slim` (4 layers, 127 MiB unpacked, via mirror.gcr.io) | 4.2 s | |

## Limitations and next steps

See [PROGRESS.md](PROGRESS.md). The main gaps right now are `exec` into a
running container, user namespaces, bridge networking with port publishing,
capability dropping and seccomp. Until those land, a process that is root
inside an `mcr` container is real root on the host's kernel (as with
`docker run --privileged`, minus devices), so only run trusted images.
