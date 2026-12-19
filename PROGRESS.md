# Progress

Handoff notes between build runs. Newest first.

## Improvement run: Dec 19 2026, 3:20 AM

### Done
- **Picked host ports, port ranges, `-P` and `mcr port`.**
  - `-p` now takes `[[HOST_IP:][HOST_PORT]:]CONTAINER_PORT[/proto]`:
    `-p 80`, `-p 127.0.0.1::80` leave the host port to be picked; ranges
    `-p 8000-8002:80-82` map in order and `-p 9000-9002` picks each.
    `network.ParsePorts` replaces `ParsePort` (a range yields one mapping
    per port; mismatched range lengths are refused).
  - A host port of 0 means "pick at start". `Manager.Attach`, under the
    host-wide lease lock, calls `Assign`: scan the host's
    `ip_local_port_range` (`EphemeralRange`, Linux default on a bad file)
    from a random offset, skip ports live leases or the request's own
    mappings claim and ports `HostPortFree` can't bind now. The picked
    ports go to the nft map, the lease and `State.Network.Ports`; the
    config keeps 0, so a restart picks again (as Docker does).
  - `-P` publishes the image's `ExposedPorts` (new field in
    `oci.ContainerConfig`; `network.ExposedPorts` sorts them, skips sctp,
    expands ranges), except a port `-p` already maps.
  - `container.PublishedPorts` (picked ports while running, else config)
    feeds `ps`; new `mcr port CONTAINER [PRIVATE[/proto]]`.
- Tests: `TestParsePorts` (new forms, ranges, 1-65535, malformed),
  `TestPortStrings`, `TestExposedPorts`, `TestEphemeralRange`,
  `TestAssignPicksFreePorts` (held/own/other proto/other address/busy
  host port/wrap/exhausted/top of range), `TestHostPortFree` (real
  sockets), `TestManagerAssignsAroundLeases`, `TestCreatePublishAll`,
  `TestPortCommandErrors`, `-P`/range parse cases; integration
  `TestPublishedPortsPickedAtStart` (range, distinct ports, dial, `port`,
  `ps`, `network ls`, config keeps 0, `-P` from the probe image's
  EXPOSE, freed on rm, `port` on a stopped container). Smoke +3.
- README: features row, demo transcript (real), usage, design decision,
  sequence diagram step, tests, limitations.

### Test status
- Local (sandbox, root): `go test -race ./...` 267 pass, 0 fail, 5 skips
  (cgroup-limit tests; sandbox controllers are v1). golangci-lint v2.16:
  0 issues. Smoke 51/51 locally (`MCR_REGISTRY_MIRROR=mirror.gcr.io`).

### Next steps
1. `mcr attach` (would allow `-dt`), streaming `stats`.
2. A host range for one container port (`-p 8000-8010:80`), user-defined
   networks with container-name DNS, IPv6.
3. Allow-list seccomp profile (Docker's default), or load a JSON profile.

## Improvement run: Dec 13 2026, 3:20 AM

### Done
- **Terminals: `run -t` and `exec -t`** (and `-it`, `-ti`, `-dit` style
  grouped flags through `expandShortFlags`; `run -i` is accepted, stdin is
  always attached in the foreground). New package `internal/pty`.
  - The pty comes from the container's own devpts (`newinstance`), like
    runc: `tty` prints `/dev/pts/0`, which exists inside, and the slave is
    owned by the command's user, also under `--userns auto`.
  - run: init opens `/dev/ptmx` after `pivot_root`, fchowns the slave,
    dup3s it onto 0-2, `setsid` + `TIOCSCTTY`, and sends the master to the
    host over a `SOCK_SEQPACKET` socketpair (`SCM_RIGHTS`, fd after the
    idmap tree fds, `Config.ConsoleFD`). With `--init` the forked command
    leads the session instead (`Setsid/Setctty`), so Ctrl-C signals it once.
    The host receives with a 5 s `SO_RCVTIMEO` and closes its copy of
    init's end right after start, so an init that dies reads as EOF.
  - exec: the host opens `/proc/<pid>/root` + `dev/pts/ptmx` with
    `openat2(RESOLVE_IN_ROOT|RESOLVE_NO_MAGICLINKS, O_NONBLOCK)`, requires
    `fstatfs` = devpts, gets the slave with `TIOCGPTPEER`, chowns it to the
    container's root under a user namespace, and the helper fchowns it to
    the command's user and starts the command with `Setsid/Setctty`.
  - Host relay (`pty.Session`): caller's terminal raw for the session and
    restored after, window size copied now and on `SIGWINCH`, output
    copied until `EIO`, 2 s drain cap. Master is non-blocking (Go poller).
  - `-dt` is refused (no attach); `StartDetached` refuses a tty container.
- Probe modes `tty` (isatty, name, exists, owner, stdio-same, ctty,
  leader, foreground, size), `tty-int`, `readline`.
- Tests: `internal/pty` unit tests (peer, openat2 refusing a file, a FIFO
  without blocking and symlinks out of the root, fd passing and EOF, raw
  mode/restore, size, relay drain and timeout, SIGWINCH mirroring with a
  second pty as the caller's terminal), `-it` parsing and expansion,
  integration `TestRunTerminal`, `TestRunTerminalExitCodeAndErrors`,
  `TestRunTerminalInput` (Ctrl-C as SIGINT with and without `--init`,
  echoed line), `TestExecTerminal` (plain and userns, users, Ctrl-C).
  Smoke +4 (busybox `tty`, stderr on the tty, `-it` shell exit code, exec
  -t into a userns container).
- README: intro, `-it` demo (real transcript through `script`), Terminals
  feature row, usage, package table, design decision, tests, limitations.

### Test status
- Local (sandbox, root): `go test -race ./...` 258 pass, 0 fail, 5 skips
  (cgroup-limit tests; sandbox controllers are v1). Terminal tests passed
  10x in a row. golangci-lint v2.16: 0 issues. Smoke 48/48 locally.

### Next steps
1. `mcr attach` (would allow `-dt`), streaming `stats`.
2. Networking extras: random host port for `-p CTR`, port ranges,
   user-defined networks with container-name DNS, IPv6.
3. Allow-list seccomp profile (Docker's default), or load a JSON profile.

## Run 6: Dec 12 2026, 10:40 PM (final run of the slot)

### Done
- **`mcr stats [--interval D] [--json] [CONTAINER...]`**: samples every
  container's cgroup twice over one window (default 500 ms) and prints
  CPU % (100 = one CPU), memory usage / `memory.max`, pids / `pids.max` and
  OOM kills. A controller that isn't enabled shows `-` instead of 0.
  `ComputeStats` is pure (counter going backwards, zero window, unlimited
  memory all tested). In CI a busy loop under `--cpus 0.5` reads 50.00 %.
- **`mcr prune [-a]`**: removes stopped containers (never `created` ones,
  which may be starting); `-a` then removes images no remaining container
  was created from, through `rmi`'s layer GC.
- **Bug fix in `rmi`**: an ID prefix such as `3f2a9c` also parses as a
  reference (`docker.io/library/3f2a9c:latest`), so removing a multi-tag
  image by ID "untagged" a reference it never had and silently did
  nothing. It now untags only a reference the image really has; an ID
  removes the image with all its tags. New test failed before the fix.
- **README drift test** (`TestReadmeDocumentsTheCLI`): every command in
  `mcr --help`, every flag each command's `-h` lists and every `MCR_*`
  variable must be in the README's Usage section. It found `version` and
  run's `--platform` undocumented (fixed).
- Probe `spin` mode; integration tests for stats (CPU near 50 % under
  `--cpus 0.5`, limits, table and JSON) and prune (only stopped containers,
  image in use kept); smoke +3 checks and prints the capped spinner's stats
  to the CI log (that output is the README demo).
- README: intro, demo (stats from CI, prune from the sandbox), features
  row, usage, test coverage, line counts, limitations.

### Test status
- Local (sandbox, root): `go test -race ./...` all packages pass: 237 test
  results, 0 fail, 5 skips (the cgroup-limit tests, now including
  `TestStatsReportsCgroupUsage`; this sandbox's controllers are on cgroup
  v1). golangci-lint v2.16: 0 issues. Smoke 44/44 (cgroup and egress
  checks skip locally).
- CI on a736acd, all 4 jobs green: 237 test results pass as root (0 fail,
  0 skip), smoke 50/50.

### Next steps (if the project is picked up again)
1. `-t` (pty) for run and exec; streaming `stats`.
2. Networking extras: random host port for `-p CTR`, port ranges,
   user-defined networks with container-name DNS, IPv6.
3. Allow-list seccomp profile (Docker's default), or load a JSON profile.

## Run 5: Dec 12 2026, 4:40 PM

### Done
- **Idmapped bind mounts** (`-v SRC:DST:idmap`, `ro,idmap`; options are a
  comma list of ro/rw/idmap). Needs a user namespace (refused at create
  otherwise). The host clones SRC with `open_tree(OPEN_TREE_CLONE|AT_RECURSIVE)`,
  `mount_setattr` sets IDMAP (+RDONLY) and MS_PRIVATE recursively, and the
  detached tree goes to init as an ExtraFile (fd 5+, `Mount.TreeFD` on the
  init config only). init `move_mount`s it in order among the other mounts
  and closes the fd before exec. Host uid 0 = container root; container uid
  N writes as host uid N. Works under 0700 parents (the host opened the path).
- **CI caught a propagation bug** in the first push: on a shared `/` the
  moved clone lost its submount (it stayed a peer of the host's mounts).
  Fixed by making the clone private; reproduced and verified locally with
  `unshare -m --propagation shared`.
- **`--init`**: init forks the command instead of exec'ing it and stays as
  PID 1 (already confined, as the container's user): reaps all children,
  forwards every signal but SIGCHLD/SIGURG, exits with the command's status
  (128+sig if killed). init now starts with `GOMAXPROCS=1` (5 threads
  instead of 8; also ~1 ms faster `run`).
- **Bridge IPAM goes round** (next free address after `last-ip`, wrapping)
  instead of lowest-free: the bridge c2c and userns+bridge tests failed
  about 1 run in 5 locally with "connection refused" because a just-exited
  container's namespace (torn down asynchronously, its veth still a bridge
  port with the same IP and derived MAC) answered for the address handed
  straight to the next container. Seen by listing `/sys/class/net/mcr0/brif`
  right after a `--rm` exit. 15 repeated bridge/integration runs pass after.
- Probe: `fds` (open fd targets) and `orphan` (leaves a grandchild to PID 1,
  counts zombies).
- `TestPidsLimitEnforced` was flaky in CI (probe needed 6 threads to start
  under pids.max=5 on a 4-CPU runner); it now runs the probe with
  `GOMAXPROCS=1`.
- Smoke: +6 checks (idmap owners/write/ro, busybox sleep ignores SIGTERM as
  PID 1 -> 137, `--init` forwards it -> 143, `--init` parent is pid 1).
- README: intro, demo (idmap volume, `--init` stop timing), features rows,
  usage, package rows, test coverage, 2 design decisions, benchmarks,
  limitations.

### Test status
- Local (sandbox, root): `go test -race ./...` all packages pass: 229 test
  results (179 top-level), 0 fail, 4 skips (the same cgroup-limit tests;
  this sandbox's controllers are on cgroup v1). golangci-lint v2.16: 0
  issues. Smoke 43/43 (cgroup and egress checks skip locally).
- CI on 4a87045, all 4 jobs green: 229 test results pass as root (0 fail,
  0 skip), smoke 47/47. Earlier pushes this run failed and were fixed:
  c5f9ce9 (propagation bug, exact fd list, flaky pids test) and b28bafe
  (the Go runtime keeps cgroup `cpu.max` open, so the fd check now
  allows it).

### Next steps
1. `-t` (pty) for run and exec, `mcr stats`, `mcr prune`.
2. Networking extras: random host port for `-p CTR`, port ranges,
   user-defined networks with container-name DNS, IPv6.
3. Allow-list seccomp profile (Docker's default), or load a JSON profile.

## Run 4: Dec 12 2026, 10:40 AM

### Done
- **Bridge networking** (`--net bridge`; the default stays `none`):
  - `internal/netlink`: rtnetlink client from the kernel ABI (attribute and
    message encoding, extended-ack errors, bridge with fixed MAC, veth pair
    whose peer is created inside another netns via `IFLA_NET_NS_FD`,
    link up/master, IPv4 address, default route, `DialNetns` = socket opened
    inside a namespace by a briefly switched locked thread).
  - `internal/network`: config from `MCR_BRIDGE` / `MCR_BRIDGE_SUBNET` /
    `MCR_RUN_DIR` (defaults `mcr0`, `10.88.0.0/16`, `/run/mcr`), host-wide
    lease IPAM under one flock (lease = ip + container + init pid/start time +
    ports; dead or zombie owners reclaimed on the next allocation), MAC derived
    from the IP, `-p [IP:]HOST:CTR[/tcp|udp]` with conflict checks, nftables
    table `ip mcr_<bridge>` (two DNAT maps, masquerade, loopback masquerade +
    `route_localnet`), `create element` so two containers can't share a host
    port, ruleset re-applied only when its digest changes or the table is
    gone, `resolv.conf` (loopback servers dropped, systemd-resolved upstream
    file preferred, 8.8.8.8 fallback) and `hosts` generation, Attach/Detach/
    Leases/Prune.
  - Runtime: the host attaches the network after clone while init waits for
    its config, then binds `/etc/hosts` + `/etc/resolv.conf` (chowned to the
    remapped root with `--userns`). Detach on every exit path (wait, failed
    start, settle after a dead monitor, rm). State records the attachment.
  - CLI: `--net bridge`, `-p` (repeatable), PORTS column in `ps`,
    `mcr network ls|prune`, env vars in usage.
- Perf: `run --rm --net bridge` 74 -> 20 ms p50 (none: 16 ms) by leaving the
  veth to the kernel (explicit delete waited for an RCU grace period) and
  caching the ruleset (a chain flush is a 30 ms commit).
- **Bug fix**: `mcr stop` on a `run -d --rm` container failed with "no such
  container" because the monitor removed it while stop waited; settle now
  treats a removed container as stopped (new integration test failed 3/3
  without the fix).
- `procfs.Running` (pid + start time + not a zombie).
- CI caught a hairpin bug: container -> host:published port -> other
  container timed out on the runner (no `br_netfilter`, so the reply crossed
  the bridge past conntrack); passed locally only because this sandbox loads
  `br_netfilter`. Fixed with `ip saddr SUBNET oifname BRIDGE ct status dnat
  masquerade`; reproduced and verified locally with
  `bridge-nf-call-iptables=0`.
- Tests: netlink encoding + privileged round trips in a throwaway netns;
  network unit tests (ports, config, IPAM, ruleset, resolv.conf, reclaim,
  detach); CLI/container tests; 6 bridge integration tests on their own
  bridge `mcrt0`/`10.213.7.0/24` (eth0 + MAC + hosts/resolv, c2c without NAT,
  host to container, published ports incl. 127.0.0.1-only mapping and
  conflicts, egress masqueraded into a fake "internet" netns, userns +
  bridge, stale lease reclaim); smoke +13 bridge checks (egress required in
  CI via `SMOKE_REQUIRE_EGRESS=1`).
- CI: installs nftables if missing and inserts iptables FORWARD accepts for
  `mcr0`/`mcrt0` (Docker on the runner sets FORWARD to DROP).
- README: features row, demo, bridge sequence diagram, package rows, usage,
  env vars, 6 design decisions, benchmarks, limitations.

### Test status
- Local (sandbox, root): `go test -race ./...` all packages pass: 216 test
  results (166 top-level), 0 fail, 4 skips (the same cgroup-limit tests as
  before; this sandbox's controllers are on cgroup v1). golangci-lint
  v2.16: 0 issues. Smoke 37/37 (cgroup and egress checks skip locally: no
  v2 controllers, no direct internet).
- CI on a2906ac, all 4 jobs green: 220 test results pass as root (0 fail,
  0 skip) including every bridge integration test; smoke 41/41 including
  egress from a bridge container to the internet. The first push (04b9b73)
  failed on the hairpin bug above.

### Next steps
1. Idmapped bind mounts (`-v src:dst:idmap`).
2. `-t` (pty) for run and exec, `--init`-style zombie reaping, `mcr stats`, `mcr prune`.
3. Networking extras: random host port for `-p CTR`, port ranges, user-defined
   networks with container-name DNS, IPv6.
4. Allow-list seccomp profile (Docker's default), or load a JSON profile.

## Run 3: Dec 11 2026, 10:40 PM

### Done
- **User namespaces**: `--userns auto` (lowest free 65536-id block at 2^30 that no
  container uses, picked under the store lock) and `--uidmap/--gidmap C:H:N`
  (gidmap defaults to uidmap). Mappings validated like the kernel (overlaps, 340
  lines, `(uid_t)-1`) and root must be mapped. Stored in the container config
  (`userns`); old state without it reads as none. `--net host` is refused with a
  user namespace.
- **Idmapped layers** (`internal/userns`): a throwaway userns with the mapping
  (raw child, maps written, `ns/user` opened, child killed), each layer cloned
  with `open_tree` + `mount_setattr(MOUNT_ATTR_IDMAP)`, overlay mounted by the
  host at rootfs with `lowerdir=/proc/self/fd/N`; upper dir chowned to the mapped
  root. Layers stay shared and untouched on disk.
- **init in a user namespace**: started as the namespace's root (Go UidMappings +
  Credential 0), binds the inherited (locked) rootfs onto itself before
  `pivot_root`, binds host `/dev` nodes instead of mknod, read-only remounts keep
  the locked flags (`statfs`). The host detaches its copy once init has exec'd.
  Container dirs get `o+x` (search only); ancestors without it are named in the
  error.
- **`internal/rawproc`**: raw `clone(2)` child running only nosplit raw syscalls
  (setns, become root, dup3, execveat) or holding a namespace. Used for the holder
  and for **exec into a userns container**: the raw child joins user/ipc/uts/net/
  cgroup and re-execs `__exec`; that second helper joins pid + mnt on its locked
  thread (pid: a process whose children go to another pid ns can't create
  threads; mnt: a cgo build's loader isn't in the container).
- Perf fix: moving fds to >=100 grew the fd table, which waits for an RCU grace
  period in a multithreaded process (22 ms); now >=16. Userns exec 27.7 -> 12.7 ms.
- Tests: userns unit tests (parse/validate/translate/auto), rawproc tests (incl.
  joining a userns that setns refuses to Go), idmapped overlay test, store/CLI
  tests, 6 integration tests, 6 smoke checks. README: features, userns sequence
  diagram, 3 design decisions, benchmarks, limitations.

### Test status
- Local (sandbox, root): `go test -race ./...` all packages pass (same 4
  cgroup-limit skips as before; every userns test runs here). Unit tests for
  rawproc/userns/container/cli also pass as uid 65534. golangci-lint: 0 issues.
  Smoke 24/24 (cgroup checks skip locally).
- CI on fc13987 (and 817969b before the fd fix), all 4 jobs green: 190 test
  results pass as root (0 fail, 0 skip), including all userns integration tests
  on Ubuntu 24.04; smoke 27/27.

### Next steps
1. Bridge networking: `mcr0` bridge, veth pair, IPAM, NAT via nftables, `-p`
   (with userns: create the veth from the host, move it into the container ns).
2. Idmapped bind mounts (`-v src:dst:idmap`).
3. `-t` (pty) for run and exec, `--init`-style zombie reaping, `mcr stats`, `mcr prune`.
4. Allow-list seccomp profile (Docker's default), or load a JSON profile.

## Run 2: Dec 11 2026, 4:40 PM

### Done
- **Security profile** (`internal/security`): Docker's default capability bounding
  set (`CapBnd 00000000a80425fb`), `--cap-add`/`--cap-drop` (names, `ALL`,
  comma lists), `--privileged`, `--security-opt no-new-privileges[=true|false]`,
  `--security-opt seccomp=unconfined`. Stored in the container config (`security`),
  so exec reuses it; state from run 1 without the field reads as the default.
- **Seccomp** compiled by hand into classic BPF (no libseccomp/cgo) for amd64 and
  arm64: foreign audit arch -> kill, x32 -> EPERM, deny list modelled on Docker's
  (keyrings, kexec, modules, mount API, unshare/setns, bpf, perf, clock setting...),
  capability-gated rules lift when the container holds the capability (Docker
  semantics), clone with namespace flags -> EPERM, clone3 -> ENOSYS.
- Applied to **every thread** (AllThreadsSyscall + SECCOMP_FILTER_FLAG_TSYNC) before
  the user switch; cgo builds fall back to a locked thread. First version locked the
  thread in init, and CI caught that the extra Go template thread broke
  `--pids-limit 5`.
- **`mcr exec [-e] [-w] [-u] [-i] CONTAINER CMD`**: helper `mcr __exec` started into
  the container's cgroup with CLONE_INTO_CGROUP, locks a thread, `unshare(CLONE_FS)`,
  joins ipc/uts/net/cgroup/pid/mnt via setns (skips shared ones, e.g. `--net host`;
  pid start time re-checked after opening the ns fds), resolves user/PATH/cwd inside,
  applies the profile, forks the command from that thread, forwards signals and
  returns its exit code. Not tied to the CLI's lifetime (like docker exec); dies
  with the container. Lesson: Go's `Pdeathsig` can't be used across a pid namespace
  (the child sees getppid() == 0 and kills itself).
- Flag parse errors now exit 2 for every command (were 125).
- Smoke: 18 checks locally (exec, stdin, exit code, default caps, seccomp blocks
  mount, privileged mount, Seccomp: 2); cgroup checks still CI-only.
- README: features, exec sequence diagram, usage, design decisions (seccomp layout,
  all-threads confinement, exec without cgo), benchmarks (exec p50 10.4 ms;
  seccomp + caps add ~0.7 ms to run).

### Test status
- Local (sandbox, root): all packages pass, with and without `-race`; integration
  suite passes with the same 3 cgroup-limit skips as run 1 (plus the new
  `TestExecRunsInTheContainersCgroup`, also cgroup-only). golangci-lint: 0 issues.
- CI (3725b2f, all 4 jobs green): as root on Ubuntu 24.04 with cgroup v2, 169 test
  results pass (top-level + subtests), 0 fail, 0 skip, including
  `TestPidsLimitEnforced` and `TestExecRunsInTheContainersCgroup`; smoke 21/21.
  Earlier runs this session failed and were fixed: 57006a6 (`--pids-limit 5` broken
  by LockOSThread's extra thread) and 318f94d (smoke builds with cgo, where
  AllThreadsSyscall returns ENOTSUP).

### Next steps
1. User namespaces (`--userns`, uid/gid maps; idmapped mounts or chown for upper).
2. Bridge networking: `mcr0` bridge, veth pair, IPAM, NAT via nftables, `-p`.
3. `-t` (pty) for run and exec, `--init`-style zombie reaping, `mcr stats`, `mcr prune`.
4. Allow-list seccomp profile (Docker's default), or load a JSON profile.

## Run 1: Dec 11 2026, 10:40 AM (first build)

### Done
- Go 1.26 module `github.com/mananbatraa/mini-container-runtime`, CLI `mcr`.
- **Image pull from scratch**: reference parsing (Docker normalisation), distribution
  client (anonymous bearer tokens, index -> platform manifest, retries, Docker Hub
  mirror, insecure/loopback registries), sha256 verification of manifests, configs
  and blobs, plus verification of each layer's uncompressed diff ID while unpacking.
- **Layer store**: unpacked per diff ID (shared between images), staging + atomic
  rename, concurrent pulls safe, `images.json` index under flock, `rmi` with layer GC
  that keeps layers used by containers.
- **Hardened unpacking**: `SecureJoin` resolves symlinks with the layer as `/`;
  `..`/absolute/symlink/hardlink escapes are blocked (tested); whiteouts -> overlayfs
  char 0/0 + `trusted.overlay.opaque`, or applied directly; gzip/zstd/plain.
- **Container init** (`mcr __init`, PID 1): rprivate `/`, overlay mounted inside the
  container's mount namespace, proc, /dev tmpfs + device nodes, devpts, shm, mqueue,
  sysfs ro, cgroup2 ro, bind mounts (`-v`), `pivot_root(".", ".")`, Docker's masked and
  read-only /proc paths, `--read-only`, hostname, `lo` up, user resolution from the
  image's passwd/group, exec. Setup errors come back over a CLOEXEC error pipe.
- **Namespaces**: PID, mount, UTS, IPC, net (`--net none` default / `host`), cgroup.
- **cgroups v2**: memory.max (+swap 0), cpu.max, pids.max; `clone3(CLONE_INTO_CGROUP)`;
  stats, OOM detection, `cgroup.kill`, cleanup.
- **Lifecycle**: `run` (foreground with signal forwarding / `-d` under a `__shim`
  monitor in its own session, logs to file), `ps`, `stop` (TERM then KILL), `kill`,
  `rm [-f]`, `logs`, `inspect`, `--rm`, unique names, ID prefixes, pid-reuse guard.
- Fixed after the first CI run: `--net host` containers failed with EBUSY mounting
  their cgroup2 (recursive /sys bind brought the host's cgroupfs along); CI step had
  no pipefail, so that failure didn't fail the job.
- Tests: unit tests for every package; integration suite runs the real binary as root
  against an in-memory registry with a static probe image; `scripts/smoke.sh` uses
  real alpine/busybox. CI: lint, unprivileged unit tests, root integration tests with
  `MCR_REQUIRE_INTEGRATION=1 MCR_REQUIRE_CGROUPS=1` (fails on any SKIP), smoke.
- README with architecture + start-sequence Mermaid diagrams, design decisions,
  benchmarks (run --rm true: p50 14.7 ms).

### Test status
- CI (be0930d, all 4 jobs green): as root on Ubuntu 24.04 with cgroup v2, 115 test
  results pass (92 top-level + subtests), 0 fail, 0 skip; unprivileged unit job green;
  smoke 13/13 checks against real alpine/busybox including memory.max, cpu.max and an
  OOM kill.
- Local (sandbox, root): 92 top-level tests pass, 0 fail, 3 skip.
  golangci-lint v2.16: 0 issues.
- The 3 skips are the cgroup *limit* tests (`TestCgroupLimitsApplied`,
  `TestPidsLimitEnforced`, `TestMemoryLimitOOMKill`): this sandbox runs a hybrid
  cgroup hierarchy whose memory/cpu/pids controllers are held by cgroup v1 (used by the
  sandbox itself), so they can't be enabled in v2 here. CI (Ubuntu 24.04, unified
  cgroup v2) runs them and fails if they skip. The smoke script's cgroup checks skip
  locally for the same reason and are required in CI.

### Next steps
1. `mcr exec CONTAINER CMD`: join the container's namespaces. Needs a cgo constructor
   (like runc's nsexec) because a multithreaded Go process can't `setns` into a mount
   or user namespace; start it with `CLONE_INTO_CGROUP` so it is limited too.
2. User namespaces (`--userns`, uid/gid maps; chown or idmapped mounts for the upper dir).
3. Bridge networking: `mcr0` bridge, veth pair, IPAM, NAT via nftables, `-p` port publish.
4. Security: drop capabilities to Docker's default set, `no_new_privs`, a seccomp filter.
5. `-t` (pty), `--init`-style zombie reaping, `mcr stats`, `mcr prune`.
