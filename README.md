# mcr: a minimal container runtime in Go

[![CI](https://github.com/mananbatraa/mini-container-runtime/actions/workflows/ci.yml/badge.svg)](https://github.com/mananbatraa/mini-container-runtime/actions/workflows/ci.yml)

`mcr` pulls OCI images straight from a registry and runs them as Linux
containers: new PID, mount, UTS, IPC, network and cgroup namespaces, an
overlayfs root built from the image layers, `pivot_root` into it, and cgroup v2
limits on memory, CPU and process count. Processes are confined like
Docker's defaults (14 capabilities, a seccomp filter), `--userns auto` gives a
container its own user namespace (root inside is an unprivileged uid on the
host, with image layers and `-v ...:idmap` volumes shown through idmapped
mounts), `--init` puts a zombie-reaping, signal-forwarding PID 1 in front of
the command, `mcr exec` joins a
running container, user namespace included, `-it` gives `run` and `exec` a
real terminal from the container's own devpts (so `sh`, `top` and Ctrl-C
behave), and `--net bridge -p 8080:80`
puts a container on a host bridge with NAT and published ports, configured
over a netlink client written for this project. `mcr stats` shows live CPU,
memory and pid usage from each container's cgroup, and `mcr prune` cleans up
stopped containers and unused images. There's no Docker,
containerd, runc or CNI plugin underneath. Everything from the registry
protocol up to `execve` is in this repository, in about 10,100 lines of Go
(plus 6,900 lines of tests), with no cgo. The only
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
$ sudo mcr exec web sh -c 'ps; grep -E "CapBnd|Seccomp:" /proc/self/status'
PID   USER     TIME  COMMAND
    1 root      0:00 sh -c while true; do date; sleep 5; done
    7 root      0:00 sleep 5
    9 root      0:00 sh -c ps; grep -E "CapBnd|Seccomp:" /proc/self/status
   10 root      0:00 ps
CapBnd:	00000000a80425fb
Seccomp:	2
$ sudo mcr exec web mount -t tmpfs tmpfs /mnt
mount: permission denied (are you root?)
$ sudo mcr stop web && sudo mcr rm web

$ sudo mcr run -d --name isolated --userns auto alpine:3.20 sleep 600 >/dev/null
$ sudo mcr exec isolated sh -c 'id; cat /proc/self/uid_map; ls -l /etc/shadow'
uid=0(root) gid=0(root) groups=1(bin),2(daemon),3(sys),4(adm),6(disk),10(wheel),11(floppy),20(dialout),26(tape),27(video)
         0 1073741824      65536
-rw-r-----    1 root     shadow         260 Apr 15  2026 /etc/shadow
$ ps -o uid,cmd -C sleep        # on the host, the container's root is uid 2^30
  UID CMD
1073741824 sleep 600

$ sudo mkdir /srv/data && echo hi | sudo tee /srv/data/hello >/dev/null
$ sudo mcr run --rm --userns auto -v /srv/data:/data:idmap alpine:3.20 sh -c 'ls -ln /data; touch /data/new'
-rw-r--r--    1 0        0                3 Dec 12 23:50 hello
$ ls -ln /srv/data/new      # written by the remapped root, stored as host root: no chown needed
-rw-r--r-- 1 0 0 0 Dec 12 23:50 /srv/data/new

$ sudo mcr run -d --name sleepy busybox:1.37 sleep 600 >/dev/null
$ time sudo mcr stop sleepy    # PID 1 has no SIGTERM handler: the kernel drops it, stop waits 10 s for SIGKILL
real    0m10.04s
$ sudo mcr run -d --name sleepy2 --init busybox:1.37 sleep 600 >/dev/null
$ time sudo mcr stop sleepy2   # --init forwards SIGTERM to sleep, which dies at once (exit 143)
real    0m0.03s

$ sudo mcr run -d --rm --name web --net bridge -p 8080:80 busybox:1.37 httpd -f -p 80 -h /etc >/dev/null
$ sudo mcr ps
CONTAINER ID   IMAGE          COMMAND                    CREATED       STATUS   PID     MEMORY   PORTS                  NAMES
70371865ecd0   busybox:1.37   "httpd -f -p 80 -h /etc"   seconds ago   Up 1s    29890   -        0.0.0.0:8080->80/tcp   web
$ curl -s localhost:8080/hostname          # published port, DNAT through an nftables map
70371865ecd0
$ sudo mcr run --rm --net bridge busybox:1.37 wget -qO- http://10.88.0.2/hosts   # container to container
127.0.0.1	localhost
::1	localhost ip6-localhost ip6-loopback
10.88.0.2	70371865ecd0
$ sudo mcr network ls
bridge mcr0  subnet 10.88.0.0/16  gateway 10.88.0.1  nftables table ip mcr_mcr0
IP          CONTAINER ID   PID     HOST VETH         PORTS
10.88.0.2   70371865ecd0   29890   mcr70371865ecd0   0.0.0.0:8080->80/tcp

$ sudo mcr rm -f web >/dev/null
$ sudo mcr run -d --rm --name web2 --net bridge -p 127.0.0.1::80 -p 9000-9001 busybox:1.37 httpd -f -p 80 -h /etc >/dev/null
$ sudo mcr port web2                       # no host port given: picked from ip_local_port_range
80/tcp -> 127.0.0.1:59812
9000/tcp -> 0.0.0.0:59813
9001/tcp -> 0.0.0.0:59814
$ curl -s "http://$(sudo mcr port web2 80)/hosts" | tail -1
10.88.0.11	3815ea9cc509

$ sudo mcr run -d --name spin --cpus 0.5 -m 64m --pids-limit 30 busybox:1.37 sh -c 'while :; do :; done' >/dev/null
$ sudo mcr stats --interval 1s   # one sample of every running container; --json for scripts
CONTAINER ID   NAME   CPU %    MEM USAGE / LIMIT      MEM %   PIDS     OOM KILLS
7644ff9666fb   spin   50.00%   936.0 KiB / 64.0 MiB   1.43%   1 / 30   0
$ sudo mcr rm -f spin >/dev/null; sudo mcr run --name once busybox:1.37 true
$ sudo mcr prune -a           # stopped containers, then images no container uses
Deleted container: 7cd66e03320e once
Deleted image: 30ecbe150909 docker.io/library/busybox:1.37
Removed 1 containers, 1 layers
```

An interactive shell (`-it`) gets a terminal from the container's own devpts,
the size of the caller's window, and Ctrl-C:

```console
$ sudo mcr run --rm -it busybox sh
/ # tty; ls -l $(tty); stty size
/dev/pts/0
crw--w----    1 root     root      136,   0 Dec 13 10:28 /dev/pts/0
33 101
/ # exit 5
$ echo $?
5
```

## Features

| Area | What it does |
| --- | --- |
| Image pull | Distribution API client with anonymous bearer-token auth, multi-arch index resolution for the host platform, retries with backoff, Docker Hub mirror support (`MCR_REGISTRY_MIRROR`) |
| Integrity | Every manifest, config and layer is checked against its sha256 digest and size, and each layer's **uncompressed** stream is checked against the config's `diff_id` while it is unpacked |
| Layer store | One unpacked directory per diff ID, shared between images. Layers are unpacked in a staging dir and renamed in atomically, so concurrent pulls are safe. gzip, zstd and plain tar layers are supported |
| Safe unpacking | `..`, absolute paths, symlink and hardlink tricks can't write outside the layer directory (symlinks are resolved with the layer as `/`). Whiteouts become overlayfs 0/0 char devices and `trusted.overlay.opaque` xattrs |
| Namespaces | PID, mount, UTS, IPC, network (`--net none`, the default, gives a fresh namespace with loopback up; `--net bridge` adds `eth0` on the host bridge; `--net host` shares the host's), cgroup, and optionally user |
| Bridge network | `--net bridge`: a `mcr0` bridge holding the subnet's gateway (`10.88.0.0/16` by default), a veth pair per container whose far end is created directly in the container's namespace as `eth0`, an address from a host-wide lease-based IPAM, a MAC derived from the address, a default route, and generated `/etc/hosts` and `/etc/resolv.conf`. Outbound traffic is masqueraded; `-p [IP:]HOST:CONTAINER[/tcp\|udp]` publishes ports through one nftables map lookup, reachable from other machines, from the host (`127.0.0.1` too) and from other containers. Leave the host port out (`-p 80`, `-p 127.0.0.1::80`) or use `-P` for the image's `EXPOSE`d ports, and a free one is picked from the host's ephemeral range at start, skipping ports other containers publish and ports a host process is bound to; ranges (`-p 8000-8002:80-82`) map in order. `mcr port` shows what was picked. Works with `--userns auto`. `mcr network ls` shows leases, `mcr network prune` removes the bridge and table |
| User namespaces | `--userns auto` maps the container's ids 0-65535 to a block of host ids no other container uses (starting at 2^30); `--uidmap`/`--gidmap CONTAINER:HOST:SIZE` set them by hand. Image layers are shown through **idmapped mounts**, so a file the image ships as root is owned by the container's root, while the layer on disk stays shared and untouched (no chown copies). Root inside has its capabilities only over the container's own namespaces and files: host files are `nobody` to it. `-v SRC:DST:idmap` (or `ro,idmap`) shares a host directory or file through the same mapping: host uid 0 is the container's root and container uid N writes as host uid N, without chowning anything |
| Root filesystem | overlayfs (image layers read-only, a writable upper dir per container) mounted inside the container's own mount namespace, then `pivot_root(".", ".")`. `--read-only` and `-v host:ctr[:ro]` bind mounts are supported |
| /proc, /dev, /sys | Fresh procfs, tmpfs `/dev` with the standard device nodes, private devpts, `/dev/shm`, read-only sysfs and cgroupfs. Docker's masked and read-only `/proc` paths are applied |
| cgroups v2 | `-m`, `--cpus`, `--pids-limit` write `memory.max` (swap off), `cpu.max` and `pids.max`. The init process is born inside its cgroup via `clone3(CLONE_INTO_CGROUP)`, so it never runs unlimited. OOM kills are recorded and shown by `ps -a` |
| Users | `-u name`, `-u uid:gid` and the image's `User` are resolved against the image's `/etc/passwd` and `/etc/group`, including supplementary groups |
| Security | Docker's default capability bounding set (`CapBnd 00000000a80425fb`), `--cap-add`/`--cap-drop` (names or `ALL`), a seccomp-BPF filter compiled from scratch for amd64 and arm64 (no libseccomp), `--security-opt no-new-privileges`, `--security-opt seccomp=unconfined`, `--privileged` |
| `--init` | init stays as PID 1, forks the command, reaps every zombie in the namespace (orphans of daemons and shells), forwards every signal to the command and exits with its status. Without it the kernel drops any signal the command has no handler for, so `mcr stop` waits for the SIGKILL |
| Terminals | `run -t` / `exec -t` (`-it` works) give the command a pseudo-terminal allocated from the **container's own devpts**, so `tty` prints `/dev/pts/0`, which exists inside, and the slave belongs to the command's user (also under `--userns auto`). The command leads a new session with it as controlling terminal and is its foreground process group, so Ctrl-C is a SIGINT for the command (with `--init`, the command leads the session, not the supervisor). The caller's terminal goes raw for the session and its window size follows on every `SIGWINCH`. init hands the master to the host over a unix socket (`SCM_RIGHTS`); exec opens it through `/proc/<pid>/root` with `openat2(RESOLVE_IN_ROOT)`, checks it is on devpts, and takes the slave with `TIOCGPTPEER` |
| exec | `mcr exec [-e] [-w] [-u] [-i] [-t] CONTAINER CMD` joins the container's user, IPC, UTS, net, cgroup, PID and mount namespaces from pure Go, starts inside its cgroup (so it counts against its limits) and gets the same capabilities and filter as init |
| Lifecycle | `run` (foreground with signal forwarding, or `-d` under a monitor process), `ps`, `stop` (SIGTERM, then SIGKILL after `-t`), `kill`, `rm [-f]`, `logs`, `inspect`, `--rm` |
| Stats and cleanup | `mcr stats [--interval D] [--json] [CONTAINER...]` samples every container's cgroup twice over one window and shows CPU % (100 = one CPU, so `--cpus 0.5` caps it near 50), memory usage against `memory.max`, pids against `pids.max` and OOM kills; a controller that isn't enabled shows `-`, not a misleading 0. `mcr prune` removes stopped containers (never created ones, which may be starting) and `-a` also removes images no container was created from, with the same layer GC as `rmi` |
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
    rt --> nw[network.Manager]
    nw --> nl[netlink.Conn]
  end
  reg -- "HTTPS: token, manifests, blobs" --> R[(OCI registry)]
  arc --> L[("layers/&lt;diffID&gt;/diff")]
  cg --> CG[("/sys/fs/cgroup/mcr/&lt;id&gt;")]
  cs --> S[("containers/&lt;id&gt;/config.json, state.json, upper/, work/")]
  nw --> LS[("/run/mcr/net/&lt;bridge&gt;/leases/&lt;ip&gt;")]
  nw -- "nft -f: table ip mcr_&lt;bridge&gt;" --> NF[(nftables)]
  nl -- "RTM_NEWLINK / NEWADDR / NEWROUTE" --> BR["bridge mcr0 + veth pairs"]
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

With `--net bridge` the host wires the network while init is still waiting
for its config, so nothing in the container runs before `eth0` is ready, and
a remapped root never has to touch host interfaces:

```mermaid
sequenceDiagram
  participant P as mcr run (parent)
  participant L as lease dir + lock (/run/mcr/net/mcr0)
  participant K as kernel (rtnetlink, nftables)
  participant I as mcr __init (blocked on fd 3)
  P->>K: clone3(... CLONE_NEWNET ...) /proc/self/exe __init
  P->>L: flock; reclaim leases whose pid + start time is gone
  P->>L: refuse host ports held by a live lease
  P->>L: pick open host ports: ephemeral range, not leased, bindable now
  P->>K: bridge mcr0 (fixed MAC) + gateway address, up; ip_forward, route_localnet
  P->>K: nft -f ruleset (only if its digest changed or the table is missing)
  P->>L: lowest free address
  P->>K: RTM_NEWLINK veth: host end mcr<id>, peer "eth0" + MAC created in /proc/<pid>/ns/net
  P->>K: host end: master mcr0, up
  P->>K: socket inside the container's netns: lo + eth0 up, address, default route
  P->>K: nft create element published { tcp . 8080 : 10.88.0.2 . 80 }
  P->>L: write lease (ip, container, pid + start time, ports)
  P->>I: config JSON with /etc/hosts + /etc/resolv.conf bind mounts
  Note over P,K: on exit: delete the map elements and the lease;<br/>the veth goes away with the namespace
```

`mcr exec` doesn't create anything; it joins what init built:

```mermaid
sequenceDiagram
  participant E as mcr exec (CLI)
  participant H as mcr __exec (helper)
  participant K as kernel
  participant X as command (in the container)
  E->>K: clone3(CLONE_INTO_CGROUP = container's cgroup) /proc/self/exe __exec
  E->>H: exec config JSON on fd 3 (init pid + start time, args, env, user, security profile)
  H->>H: LockOSThread
  H->>K: open /proc/<pid>/ns/{ipc,uts,net,cgroup,pid,mnt}, skip ones already shared
  H->>K: re-check the pid's start time (the fds belong to the right process)
  H->>K: unshare(CLONE_FS), then setns each (mnt last)
  H->>H: resolve user, PATH and cwd inside the container
  H->>K: drop bounding set on all threads, seccomp TSYNC
  H->>X: fork from the locked thread (Credential: uid/gid/groups), execve
  H-->>E: close the error pipe: started
  X-->>H: exit status (signals from the CLI are forwarded)
  H-->>E: same exit status
```

With a user namespace the parent does more before the clone, and exec has
one more hop, because the kernel only lets a single-threaded process join a
user namespace and a Go process never is one:

```mermaid
sequenceDiagram
  participant P as mcr run / mcr exec
  participant K as kernel
  participant R as raw child (one thread, no Go runtime)
  participant H2 as mcr __exec (second helper)
  Note over P,K: run --userns auto
  P->>K: raw clone(CLONE_NEWUSER) holder, write its uid_map/gid_map, open ns/user, kill it
  P->>K: open_tree(layer, CLONE) + mount_setattr(MOUNT_ATTR_IDMAP, userns fd), per layer
  P->>K: mount overlay at rootfs, lowerdir=/proc/self/fd/N:... (host mount namespace)
  P->>K: clone3(NEWUSER|NEWNS|..., uid/gid maps, uid 0) /proc/self/exe __init
  Note right of K: init binds rootfs onto itself (the inherited mount is locked), then as before
  P->>K: detach the host's copy of the rootfs once init has exec'd
  Note over P,H2: exec into that container
  P->>R: raw clone from the first helper's locked thread
  R->>K: setns(user), setgroups/setresgid/setresuid(0), setns(ipc, uts, net, cgroup)
  R->>K: dup config pipe to fd 3, pid/mnt ns fds to 5 and 6, execveat(self, AT_EMPTY_PATH)
  H2->>K: locked thread: unshare(CLONE_FS), setns(pid), setns(mnt)
  H2->>H2: resolve user, confine, fork the command (as in the plain exec path)
```

If any setup step fails, init writes `{"step": ..., "message": ...}` to the
error pipe (fd 4) instead, and the parent reports it, e.g.
`container init: exec: "/bin/nope": executable file not found in $PATH`, with
exit code 127.

### Package layout

| Package | Responsibility |
| --- | --- |
| `cmd/mcr` | Entry point. If `argv[1]` is `__init` it becomes the container's init (or `__exec`, the exec helper) before anything else runs |
| `internal/cli` | Command parsing and output (`run`, `ps`, `images`, ...) |
| `internal/reference` | Image reference parsing and Docker-style normalisation |
| `internal/registry` | Distribution API client, plus `registrytest`, an in-memory registry and image builder for tests |
| `internal/digest`, `internal/oci` | sha256 digests and a streaming verifier; OCI/Docker manifest and config types |
| `internal/archive` | Hardened tar unpacking, whiteout handling, `SecureJoin` |
| `internal/image` | On-disk image store: pull, layer dedup, refs, removal with layer GC |
| `internal/overlay` | overlayfs mount options and mount/unmount |
| `internal/cgroups` | cgroup v2 limits, stats, kill and cleanup |
| `internal/initproc` | Everything that runs inside the new namespaces before `execve`, the `--init` supervisor, and the `exec` helper |
| `internal/security` | Capability sets, the seccomp-BPF deny list and its compiler, applying both to every thread |
| `internal/userns` | Id mappings (parse, validate like the kernel, translate), `--userns auto` block allocation, creating a user namespace, idmapped layer clones and idmapped bind-mount trees |
| `internal/rawproc` | Raw `clone(2)` of the calling thread that runs a fixed list of syscalls (`setns`, become root, `dup3`) and `execveat`, or holds a namespace until killed |
| `internal/container` | Container config/state store, start/wait/stop/remove, the detached-mode monitor |
| `internal/netlink` | rtnetlink from the kernel ABI: attribute encoding, bridges, veth pairs into another namespace, addresses, routes, extended-ack errors, and sockets opened inside another network namespace |
| `internal/network` | The bridge network: config, lease IPAM, port parsing and conflicts, the nftables ruleset and map elements, `resolv.conf`/`hosts` generation, attach/detach/prune |
| `internal/pty` | Pseudo-terminals: `/dev/ptmx` and `TIOCGPTPEER`, opening a container's devpts safely through `/proc/<pid>/root`, `SCM_RIGHTS` fd passing, raw mode, window size, and the session relay with `SIGWINCH` mirroring |
| `internal/procfs`, `internal/fsutil`, `internal/units`, `internal/netutil` | mountinfo/stat parsing, atomic JSON + flock, size parsing, `lo` up via ioctl |
| `test/probe` | Static Go binary baked into the integration-test image; each subcommand reports one fact (pid, hostname, interfaces, ...) |
| `test/integration` | Runs the real binary as root against an in-process registry |

## Usage

```text
mcr [--root DIR] COMMAND [ARGS...]

  pull [--platform os/arch] IMAGE
  images [-q]
  rmi IMAGE...              (a reference untags; an ID removes the image and all its tags)
  run [OPTIONS] IMAGE [COMMAND [ARG...]]
      --name NAME          -d (detach)            --rm
      -t (terminal; -it)   -i (stdin, always on in the foreground)
      -e KEY[=VALUE]       -w DIR                 -u USER[:GROUP]
      --hostname NAME      --net none|bridge|host --entrypoint CMD
      -p [[IP:][HOST]:]CTR[/tcp|udp] (repeatable, --net bridge; no HOST picks a free
         one; ranges: -p 8000-8002:80-82, -p 9000-9002)
      -P (publish the image's exposed ports on free host ports)
      -m 256m              --cpus 0.5             --pids-limit 100
      -v /host:/ctr[:ro|rw][,idmap]               --init
      --read-only          --platform os/arch    --pull missing|always|never
      --cap-add CAP|ALL    --cap-drop CAP|ALL     --privileged
      --security-opt seccomp=unconfined           --security-opt no-new-privileges
      --userns host|auto   --uidmap C:H:N         --gidmap C:H:N (default: as --uidmap)
  exec [-e KEY=VALUE] [-w DIR] [-u USER] [-i] [-t] CONTAINER COMMAND [ARG...]
  ps [-a] [-q]
  stop [-t SECONDS] CONTAINER...
  kill [-s SIGNAL] CONTAINER...
  rm [-f] CONTAINER...
  logs CONTAINER
  inspect CONTAINER
  port CONTAINER [PRIVATE_PORT[/tcp|udp]]   (published ports, picked ones included)
  stats [--interval 500ms] [--json] [CONTAINER...]
  prune [-a]
  network ls | prune
  version
```

| Variable | Default | Meaning |
| --- | --- | --- |
| `MCR_ROOT` | `/var/lib/mcr` | State directory: `images.json`, `layers/`, `blobs/`, `containers/` |
| `MCR_CGROUP_ROOT` | found in `/proc/self/mountinfo` | cgroup2 mount to use |
| `MCR_REGISTRY_MIRROR` | (none) | Host that serves `docker.io` pulls, e.g. `mirror.gcr.io` |
| `MCR_INSECURE_REGISTRIES` | (none) | Comma-separated hosts reached over plain HTTP (loopback always is) |
| `MCR_BRIDGE` | `mcr0` | Bridge for `--net bridge` (also names the nftables table `mcr_<bridge>`) |
| `MCR_BRIDGE_SUBNET` | `10.88.0.0/16` | Its IPv4 subnet; the first host address is the gateway |
| `MCR_RUN_DIR` | `/run/mcr` | Host-wide runtime state (leases and the network lock), shared by every `MCR_ROOT` |

Containers are referenced by name, full ID or a unique ID prefix.

## Build and run

Requirements: Linux 5.7+ (for `clone3` with `CLONE_INTO_CGROUP`), root, Go
1.26 to build, and the cgroup v2 unified hierarchy if you want resource limits.
User namespaces need Linux 5.19+ (overlayfs over idmapped layers), an
`MCR_ROOT` on a filesystem that supports idmapped mounts (ext4, xfs, btrfs),
and every directory above `MCR_ROOT` searchable by others (`o+x`): the
container's init runs as its remapped root and reaches its rootfs by path.
`mcr` adds `o+x` (search, not read) to its own root and containers
directories itself, and names any other directory that lacks it.
`--net bridge` needs the `nft` command (nftables). If Docker runs on the same
host it sets the iptables `FORWARD` policy to `DROP`, which also drops what
`mcr0` forwards; allow it the way Docker's docs describe for other bridges:
`iptables -I FORWARD -i mcr0 -j ACCEPT; iptables -I FORWARD -o mcr0 -j ACCEPT`
(CI does this).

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
| Unit (`internal/...`) | any user, `-race` | Netlink attribute/message encoding and error decoding (plus bridge/veth/address/route round trips in a throwaway network namespace as root), `-p` parsing and conflicts, subnet validation, IPAM, the nftables script, `resolv.conf` filtering, stale-lease reclaim, reference parsing, auth challenges, registry client against `registrytest` (token flow, index platform selection, digest/size/diff ID mismatches, retries), hostile tar layers (`..`, absolute paths, symlink chains, hardlinks out of root), whiteouts in both modes, image store (layer sharing, concurrent pulls, tag moves, removal with layer GC), cgroup files against a fake hierarchy, user resolution, CLI flag parsing, capability resolution (Docker's default mask), every seccomp rule through a small BPF interpreter (foreign arch killed, x32, namespace clone flags, clone3 ENOSYS, capability-gated rules), the filter enforced by the real kernel in a child process, `PATH` lookup, id-map validation and auto-block allocation, rawproc (fd moves, step errors, holder, joining a user namespace that `setns` refuses to a Go process), an overlay over an idmapped layer and a recursive, private, optionally read-only idmapped tree (as root), the `--init` reaper's exit status and signal filter, `stats` CPU/memory percentages and table (unknown vs zero usage), `prune` against a seeded store (stopped vs created containers, used vs unused images), the pty package (`TIOCGPTPEER` peer, `openat2` refusing a regular file, a FIFO without blocking and symlinks out of the root, `SCM_RIGHTS` round trip and EOF, raw mode and restore, window size, the relay draining to EIO or giving up after the drain time, raw mode and `SIGWINCH` size mirroring with another pty as the caller's terminal), grouped flags (`-it`, `-dit`, values left alone), README drift (every command, flag and `MCR_*` variable in `mcr --help` is documented here) |
| Integration (`test/integration`) | root | The real binary against an in-process registry serving an image built around `test/probe`: PID 1, hostname, mount isolation, loopback-only network, `--net host`, layers and whiteouts, overlay copy-on-write isolation, env/workdir/user/entrypoint, `--read-only`, bind mounts, `/dev` and masked `/proc` paths, init error reporting, detached lifecycle, graceful stop, SIGKILL escalation, `rm -f` cleanup, `--rm`, unique names, `rmi`, `prune` (stopped containers only, image in use kept), cgroup namespace, cgroup limits, pids limit enforcement, OOM kill, `stats` (CPU held near 50 % by `--cpus 0.5`, memory and pids limits, table and JSON); user namespaces (maps, image owners through idmapped layers, the host's view of init and upper-dir files, disjoint auto blocks, exec in the same user namespace, remapped root denied on host-root files, explicit maps with `--read-only`, invalid combinations, `-v ...:idmap` owners both ways, writes stored as host root, `ro,idmap`, a single file, the tree fd closed before exec, plain bind for contrast, idmap refused without a user namespace); `--init` (orphans reaped vs a zombie without it, command is PID 1's child, exit status, user and confinement, missing binary, SIGTERM forwarded on stop, init stays at ≤ 6 threads); capabilities/seccomp/no_new_privs read back from `/proc/self/status`, mount and unshare refused unless `SYS_ADMIN`, `--cap-drop`, `--privileged`; `exec` namespaces, env/cwd/user, exit codes, stdin, signal forwarding, dying with the container, cgroup membership and pids limit; terminals (`run -t`/`-it`/`exec -t` read back by the probe: a tty from the container's devpts that exists there, stdout and stderr on it, controlling terminal, session leader in the foreground group, owned by the command's user with and without `--userns auto` and `--init`; Ctrl-C as SIGINT through `run` and `exec`, a typed line echoed and read, exit codes, `-dt` refused); bridge networking (eth0 address and derived MAC, `/etc/hosts` and `resolv.conf`, container to container without NAT, host to container, published ports on loopback/host address/from another container, address-specific mappings, port conflicts, ports freed on `rm`, host ports picked from the ephemeral range (`-p CTR`, `-p IP::CTR`, `-P` from the image's `EXPOSE`, distinct per mapping, `mcr port`, `ps`, `network ls`, config keeps "pick at start"), egress masqueraded to a fake "internet" namespace, bridge + `--userns auto`, a crashed container's lease reclaimed) on a test bridge of its own |
| Smoke (`scripts/smoke.sh`) | root | Real `alpine` and `busybox` images from Docker Hub, including `--userns auto` runs and exec, idmapped volumes, `--init` against `busybox sleep` (SIGTERM ignored as PID 1, forwarded under `--init`), `stats` limits, `prune`, and bridge networking with `busybox httpd` behind published ports (fixed and picked), `curl` from the host and egress to the internet (required in CI) (built with cgo, which caught a bug the static integration binary could not) |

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
- **Seccomp as a hand-built BPF program.** No libseccomp (which would need
  cgo). The filter first checks the audit arch and kills a foreign one (a
  32-bit syscall table would bypass every rule), refuses x32 numbers, then
  has one `jeq nr / ret EPERM` pair per denied syscall. `clone` is refused
  only when its flags ask for a new namespace; `clone3` gets `ENOSYS`
  (its flags are in memory BPF can't read), so libc falls back to `clone`.
  As in Docker's profile, rules tied to a capability lift when the container
  holds it, and the kernel's own permission check decides. It is a deny
  list modelled on Docker's, not Docker's allow list, which is the main gap.
- **Confine every thread, not one.** Capabilities, `no_new_privs` and
  seccomp are per-thread, and a Go program has several threads. Locking one
  thread and exec'ing from it works, but `LockOSThread` starts another OS
  thread, which was enough to fail a container started with
  `--pids-limit 5` (CI caught it). So init uses `AllThreadsSyscall` for
  `prctl`/`capset` and `SECCOMP_FILTER_FLAG_TSYNC` for the filter.
  `AllThreadsSyscall` doesn't exist in cgo binaries, so there `Apply` falls
  back to locking the calling thread (the release build is `CGO_ENABLED=0`;
  the `-race` test run covers the fallback).
- **`exec` without cgo.** runc joins namespaces in C before the Go runtime
  starts, because the kernel refuses `setns` into a mount namespace while
  threads share an `fs_struct`. The helper instead locks one thread,
  `unshare(CLONE_FS)` on it, joins every namespace from that thread and
  forks the command from it, so the child inherits the thread's namespaces
  and root. The helper is started straight into the container's cgroup with
  `CLONE_INTO_CGROUP`, stays outside the container's pid namespace (the
  container can't see or signal it), and the command's parent pid inside
  is 0, as with `docker exec`. One trap: Go's `Pdeathsig` makes the child
  kill itself when `getppid()` changed, and across a pid namespace it is
  always 0, so it can't be used there.
- **Idmapped layers, not chowned copies.** Docker's userns-remap keeps a
  second, chowned copy of every layer per mapping. Here each layer is
  cloned with `open_tree(OPEN_TREE_CLONE)` and given the container's mapping
  with `mount_setattr(MOUNT_ATTR_IDMAP)`; the clones are never attached
  anywhere, overlayfs gets them as `lowerdir=/proc/self/fd/N`, and the
  layer directories stay shared by every container. A mapping needs a user
  namespace to describe it, so the parent makes a throwaway one: a raw child
  cloned with `CLONE_NEWUSER` that only blocks, whose maps are written and
  whose `ns/user` is opened before it is killed.
- **The host mounts a userns container's overlay.** A remapped root may not
  create idmapped mounts, so the parent mounts the overlay before the clone
  and init inherits it with its mount namespace. In a user namespace that
  inherited mount is locked and `pivot_root` refuses it (`EINVAL`), so init
  first binds it onto itself, which makes a mount it owns (runc does the
  same). Locked flags also mean every read-only remount repeats the mount's
  `nosuid`/`nodev`/`noexec`/atime flags read back with `statfs`, and `/dev`
  nodes are bind mounts of the host's because `mknod` needs host
  privileges.
- **Idmapped volumes travel as detached trees.** For `-v SRC:DST:idmap`
  the host clones SRC with `open_tree(OPEN_TREE_CLONE | AT_RECURSIVE)`,
  idmaps the clone and every submount below it through the container's
  mapping with `mount_setattr` (read-only too for `ro`), and hands init the
  fd. init attaches it with `move_mount` in its turn among the other
  mounts, so `-v` order and nesting work as for plain binds, and closes the
  fd before exec. Because the host opened the path, the remapped root never
  walks it: a directory under a `0700` parent works. The clone is also made
  `MS_PRIVATE`: CI (whose `/` is a shared mount) showed a clone that stayed
  a peer of the host's mounts losing its submount once moved, and a peer
  would let mounts propagate between host and container.
- **`--init` is init staying put.** Rather than ship a second binary like
  tini, the already running init forks the command instead of exec'ing it
  and becomes the supervisor, already confined and switched to the
  container's user. It subscribes to signals before the fork, gives
  `SIGCHLD` a one-slot channel (each wake drains every exited child with
  `WNOHANG`, so a dropped duplicate loses nothing), forwards everything but
  `SIGCHLD` and `SIGURG` (the Go runtime's preemption signal), and exits
  with the command's status, which ends the pid namespace. Each of its
  threads is a pid under `pids.max`, so init starts with `GOMAXPROCS=1`:
  5 threads instead of 8 on a 4-CPU host, and 1 ms faster to start.
- **The terminal comes from the container's devpts, and the host only
  holds the master.** Allocating the pty on the host and passing the slave
  in is simpler, but then `tty` names a `/dev/pts/N` that doesn't exist in
  the container and a remapped root sees the slave as `nobody`. So for
  `run -t` init opens `/dev/ptmx` after `pivot_root` (its devpts is
  `newinstance`), `fchown`s the slave to the resolved user, `dup3`s it onto
  fds 0-2, calls `setsid` + `TIOCSCTTY` (or, under `--init`, has the forked
  command do it, so Ctrl-C signals the command once instead of the
  supervisor and the command both), and sends the master back over a
  `SOCK_SEQPACKET` socketpair with `SCM_RIGHTS`, before the exec that
  closes the error pipe. `exec -t` can't use that route because nothing of
  ours runs in the container yet, so the host opens the multiplexer through
  `/proc/<init pid>/root` with `openat2(RESOLVE_IN_ROOT|RESOLVE_NO_MAGICLINKS,
  O_NONBLOCK)`, refuses anything whose `fstatfs` isn't devpts (a container
  could have put a FIFO or a symlink there), and gets the slave with
  `TIOCGPTPEER` rather than by path. Under a user namespace the host first
  chowns the slave to the container's root so the helper inside can hand it
  to the command's user. The master is wrapped non-blocking for Go's
  poller, so the relay can be stopped by closing it, and the output relay
  runs until `EIO` (the last slave holder exited), with a 2 s cap.
- **Joining a user namespace without cgo.** `setns(CLONE_NEWUSER)` fails
  with `EINVAL` in any multithreaded process. `internal/rawproc` clones the
  locked thread with raw `clone(2)` (all signals blocked) and the child runs
  only `//go:nosplit` code making raw syscalls: join the user namespace,
  `setgroups`/`setresgid`/`setresuid` to 0 (otherwise exec would recompute
  capabilities for an unmapped uid and drop them all), join IPC, UTS, net
  and cgroup, `dup3` the fds the next stage needs, restore the signal mask
  and `execveat` this binary from an fd. The second helper joins the pid
  and mount namespaces itself, on a locked thread: a process whose children
  go to another pid namespace can't create threads, which the Go runtime
  does while starting, and inside the container's mount namespace a cgo
  build's dynamic loader can't be found (the smoke test caught that one).
  The fds are moved to 16 and up, not 100: growing a multithreaded
  process's fd table waits for an RCU grace period, which made every
  userns exec 15 ms slower.
- **The host configures the container's network from outside.** CNI-style
  plugins `setns` a thread into the container's namespace; here the veth
  peer is created *in* the namespace (`IFLA_NET_NS_FD` on the peer) and
  configured through a netlink socket opened there by one briefly switched,
  locked thread (a socket stays bound to the namespace it was created in).
  init has nothing to do but bring `lo` up, and a user-namespaced container
  needs no privileges over host links.
- **Leases tied to a process, not to a state file.** Each address is a file
  under `/run/mcr/net/<bridge>/leases/` recording the container's init pid
  and start time, taken under one `flock`. Every allocation first reclaims
  leases whose process is gone (or a zombie), including their published
  ports, so a `kill -9`'d monitor or a deleted `MCR_ROOT` can't leak an
  address or block a port. Leases live on tmpfs and die with the boot, as
  the containers do. The address pool is host-wide, so several state roots
  share one bridge safely.
- **Picked host ports are chosen under the lease lock, at start.** `-p 80`
  and `-P` store "pick one" in the container's config; the attach step,
  holding the same `flock` as the address pool, scans the host's
  `ip_local_port_range` from a random offset, skips ports a live lease
  publishes and ports it can't bind right now (a host listener would be
  shadowed by the DNAT), and writes the result to the lease and the
  container's state. So two concurrent `mcr run`s can't pick the same
  port, a restart may pick a new one (as with Docker), and `ps`, `port` and
  `network ls` all read the picked port from state.
- **One map lookup for every published port.** The table has two nftables
  maps, `(proto, port) -> (container ip, port)` and the same keyed by host
  address too, and one `dnat` rule per hook reading them. Publishing is
  `create element`, which fails the transaction if the key is taken, so two
  containers can never share a host port even if they race. The ruleset is
  re-applied (atomically: maps kept, chains flushed and refilled) only when
  its digest changes or the table disappears, because a chain flush costs a
  30 ms kernel commit.
- **Loopback works for published ports.** Traffic from the host to its own
  addresses goes through the `output` hook; for `127.0.0.1` the DNAT'd
  packet leaves through the bridge, which needs `route_localnet` on it and a
  masquerade rule, or the container would answer `127.0.0.1` to itself.
- **Hairpin traffic is masqueraded.** A container reaching another one
  through a published port is DNAT'd straight back out of the bridge, and
  the reply would cross the bridge directly, skipping conntrack, with the
  wrong source address. It only worked by accident where `br_netfilter` was
  loaded (this sandbox); on the CI runner it timed out. Masquerading
  `ct status dnat` traffic leaving the bridge sends the reply back through
  the host, as Docker does.
- **MACs derived from addresses** (`02:42:` + the IPv4 bytes, as Docker
  does) and a fixed bridge MAC: an address handed to the next container
  keeps its MAC, so no neighbour cache entry goes stale, and the gateway's
  MAC doesn't change as ports join and leave the bridge.
- **The kernel deletes the veth.** Detaching only removes map elements and
  the lease; the veth pair disappears with the container's namespace.
  Deleting it explicitly waited for an RCU grace period and made every
  bridge container 55 ms slower to exit (74 ms -> 20 ms per `run --rm`).
- **Addresses go round, not lowest-first.** That namespace dies
  asynchronously: for a moment after a container exits, its veth is still
  a bridge port answering for its address and MAC (the same MAC, being
  derived from the address). A container given the address at once had
  its connections refused by the dying namespace about one test run in
  five, so IPAM hands out the next free address after the last one it gave
  (kept in `last-ip` under the run dir), as Docker does, and reuses an
  address only after wrapping round the subnet.
- **Hermetic integration tests.** The test image is built in memory around a
  static Go probe binary and served by `registrytest`, so the privileged
  suite needs no network and no distro image, and runs in about 3 seconds.

## Benchmarks

Measured on the development sandbox (Linux 6.18, 2 vCPU). Median and p95 over
30 to 50 runs, image already pulled (the run 2 rows were measured on a
4 vCPU sandbox):

| Operation | p50 | p95 |
| --- | --- | --- |
| `run --rm alpine true` (own network namespace) | 14.7 ms | 16.1 ms |
| `run --rm --net host alpine true` | 14.8 ms | 16.3 ms |
| `run --rm alpine true` with capabilities + seccomp (run 2) | 13.7 ms | 15.0 ms |
| same, `--security-opt seccomp=unconfined` | 13.0 ms | 14.4 ms |
| `exec CONTAINER true` (helper, 6 `setns`, filter, fork, exec) | 10.4 ms | 12.0 ms |
| `run --rm alpine true`, run 3 baseline (4 vCPU) | 12.4 ms | 13.5 ms |
| `run --rm --userns auto alpine true` (holder userns, idmapped layer, host overlay mount) | 14.1 ms | 14.8 ms |
| `exec CONTAINER true` into a `--userns auto` container (raw child + second helper) | 12.7 ms | 13.9 ms |
| `run --rm busybox true`, run 4 baseline | 16.3 ms | 18.1 ms |
| `run --rm --net bridge busybox true` (lease, veth, netns config; ruleset cached) | 20.0 ms | 22.3 ms |
| same, before leaving the veth to the kernel and caching the ruleset | 74.2 ms | 92.1 ms |
| `run --rm busybox true`, run 5 baseline (40 runs; init with `GOMAXPROCS=1`) | 10.4 ms | 11.4 ms (p90) |
| `run --rm --init busybox true` (supervisor forks the command, waits) | 11.7 ms | 12.1 ms (p90) |
| host `/bin/true`, for reference | 1.3 ms | |
| `pull python:3.13-slim` (4 layers, 127 MiB unpacked, via mirror.gcr.io) | 4.2 s | |

The run 4 rows (bridge networking) are 25 runs each and their second column
is p90.

## Limitations and next steps

See [PROGRESS.md](PROGRESS.md). User namespaces are opt-in (`--userns auto`),
as in Docker; without one, root in a container is uid 0 on the host with
Docker's reduced capability set and syscall filter. `--userns` doesn't
combine with `--net host` (the host's network namespace belongs to the host's
user namespace), and bind mounts (`-v`) are only idmapped with `:idmap`;
otherwise their files show as `nobody` unless the host ids fall in the
container's range. The bridge
network is IPv4 only, has one bridge per host (no user-defined networks or
container DNS names), and only checks for a host process already listening
on a port it picks; an explicit `-p 8080:80` silently shadows one (Docker's
userland proxy would fail to bind). A host range for a single container
port (`-p 8000-8010:80`) is not supported. `-t` is foreground only: there is no
`attach`, so `-dt` is refused. The other gaps are
an allow-list seccomp profile, and a streaming `stats` (it prints one
sample per call). `--pids-limit` counts threads, and a Go process (the probe,
the exec helper, the `--init` supervisor, which runs with `GOMAXPROCS=1`) uses about five, so very small limits leave little room for
`exec`.
