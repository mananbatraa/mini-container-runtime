# Progress

Handoff notes between build runs. Newest first.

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
