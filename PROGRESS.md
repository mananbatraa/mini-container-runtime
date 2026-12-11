# Progress

Handoff notes between build runs. Newest first.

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
