// Command probe is a tiny static binary baked into the integration-test
// image. Each subcommand reports one fact about the environment it runs in,
// so tests can check namespaces, mounts and limits without a distro image.
package main

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

func main() {
	if len(os.Args) < 2 {
		fail("usage: probe COMMAND [ARGS]")
	}
	args := os.Args[2:]
	switch os.Args[1] {
	case "echo":
		fmt.Println(strings.Join(args, " "))
	case "pid":
		fmt.Println(os.Getpid())
	case "hostname":
		h, err := os.Hostname()
		check(err)
		fmt.Println(h)
	case "cat":
		b, err := os.ReadFile(arg(args, 0))
		check(err)
		fmt.Print(string(b))
	case "ls":
		entries, err := os.ReadDir(arg(args, 0))
		check(err)
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		sort.Strings(names)
		fmt.Println(strings.Join(names, " "))
	case "write":
		check(os.WriteFile(arg(args, 0), []byte(arg(args, 1)), 0o644))
		fmt.Println("written")
	case "exists":
		if _, err := os.Lstat(arg(args, 0)); err != nil {
			fmt.Println("no")
			os.Exit(1)
		}
		fmt.Println("yes")
	case "exit":
		n, err := strconv.Atoi(arg(args, 0))
		check(err)
		os.Exit(n)
	case "sleep":
		d, err := strconv.ParseFloat(arg(args, 0), 64)
		check(err)
		time.Sleep(time.Duration(d * float64(time.Second)))
	case "spin":
		// Burn one CPU for the given seconds (for stats and cpu.max).
		d, err := strconv.ParseFloat(arg(args, 0), 64)
		check(err)
		fmt.Println("ready")
		end := time.Now().Add(time.Duration(d * float64(time.Second)))
		n := 0
		for time.Now().Before(end) {
			n++
		}
	case "env":
		env := os.Environ()
		sort.Strings(env)
		fmt.Println(strings.Join(env, "\n"))
	case "pwd":
		wd, err := os.Getwd()
		check(err)
		fmt.Println(wd)
	case "id":
		groups, _ := os.Getgroups()
		sort.Ints(groups)
		fmt.Printf("uid=%d gid=%d groups=%v\n", os.Getuid(), os.Getgid(), groups)
	case "netifs":
		ifs, err := net.Interfaces()
		check(err)
		for _, i := range ifs {
			state := "down"
			if i.Flags&net.FlagUp != 0 {
				state = "up"
			}
			fmt.Printf("%s %s\n", i.Name, state)
		}
	case "procs":
		entries, err := os.ReadDir("/proc")
		check(err)
		n := 0
		for _, e := range entries {
			if _, err := strconv.Atoi(e.Name()); err == nil {
				n++
			}
		}
		fmt.Println(n)
	case "fds":
		// "N TARGET" for each open fd but the one reading the directory.
		self := "/proc/" + strconv.Itoa(os.Getpid()) + "/fd"
		entries, err := os.ReadDir("/proc/self/fd")
		check(err)
		for _, e := range entries {
			target, err := os.Readlink("/proc/self/fd/" + e.Name())
			if err != nil || target == self {
				continue
			}
			fmt.Printf("%s %s\n", e.Name(), target)
		}
	case "orphan":
		// Leaves a grandchild to PID 1: a child starts it and exits at
		// once; the grandchild exits shortly after, orphaned. Then counts
		// the zombies in the pid namespace: PID 1 should have reaped it.
		if len(args) > 0 && args[0] == "child" {
			c := exec.Command("/proc/self/exe", "sleep", "0.2")
			check(c.Start())
			return
		}
		check(exec.Command("/proc/self/exe", "orphan", "child").Run())
		time.Sleep(600 * time.Millisecond)
		fmt.Printf("zombies=%d\n", zombies())
	case "spawn":
		n, err := strconv.Atoi(arg(args, 0))
		check(err)
		ok, failed := 0, 0
		var cmds []*exec.Cmd
		for i := 0; i < n; i++ {
			c := exec.Command("/proc/self/exe", "sleep", "3")
			if err := c.Start(); err != nil {
				failed++
				continue
			}
			ok++
			cmds = append(cmds, c)
		}
		fmt.Printf("spawned=%d failed=%d\n", ok, failed)
		for _, c := range cmds {
			_ = c.Process.Kill()
			_ = c.Wait()
		}
	case "alloc":
		mb, err := strconv.Atoi(arg(args, 0))
		check(err)
		var keep [][]byte
		for i := 0; i < mb; i++ {
			b := make([]byte, 1<<20)
			for j := range b {
				b[j] = byte(j)
			}
			keep = append(keep, b)
		}
		fmt.Printf("allocated %d MiB\n", len(keep))
	case "tty":
		// Facts about the terminal on stdin, one key=value per line.
		ttyFacts()
	case "tty-int":
		// Wait for a SIGINT, which a terminal sends its foreground process
		// group when it reads Ctrl-C.
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGINT)
		fmt.Println("ready")
		select {
		case <-ch:
			fmt.Println("got INT")
		case <-time.After(20 * time.Second):
			fail("no SIGINT")
		}
	case "readline":
		var line string
		_, err := fmt.Scanln(&line)
		check(err)
		fmt.Println("got " + line)
	case "trap":
		// Report SIGTERM and exit cleanly, to test graceful stop.
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGTERM)
		fmt.Println("ready")
		<-ch
		fmt.Println("got TERM")
	case "stubborn":
		// Ignore SIGTERM, so only SIGKILL ends it.
		signal.Ignore(syscall.SIGTERM)
		fmt.Println("ready")
		d, err := strconv.ParseFloat(arg(args, 0), 64)
		check(err)
		time.Sleep(time.Duration(d * float64(time.Second)))
	case "mountpoints":
		b, err := os.ReadFile("/proc/self/mountinfo")
		check(err)
		for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			f := strings.Fields(line)
			if len(f) > 4 {
				fmt.Println(f[4])
			}
		}
	case "status":
		// Print fields of /proc/self/status, e.g. CapBnd or Seccomp.
		b, err := os.ReadFile("/proc/self/status")
		check(err)
		for _, key := range args {
			for _, line := range strings.Split(string(b), "\n") {
				if k, v, ok := strings.Cut(line, ":"); ok && k == key {
					fmt.Printf("%s=%s\n", k, strings.TrimSpace(v))
				}
			}
		}
	case "mount-tmpfs":
		check(os.MkdirAll(arg(args, 0), 0o755))
		report(syscall.Mount("tmpfs", arg(args, 0), "tmpfs", 0, ""))
	case "unshare-uts":
		report(syscall.Unshare(syscall.CLONE_NEWUTS))
	case "chown":
		report(os.Chown(arg(args, 0), 1234, 1234))
	case "cgroup":
		b, err := os.ReadFile("/proc/self/cgroup")
		check(err)
		fmt.Print(string(b))
	case "stat":
		// Owner as the process sees it: "uid gid".
		var st syscall.Stat_t
		check(syscall.Lstat(arg(args, 0), &st))
		fmt.Printf("%d %d\n", st.Uid, st.Gid)
	case "readlink":
		l, err := os.Readlink(arg(args, 0))
		check(err)
		fmt.Println(l)
	case "ppid":
		fmt.Println(os.Getppid())
	case "addrs":
		// "IFACE CIDR" for every IPv4 address but loopback's.
		ifs, err := net.Interfaces()
		check(err)
		for _, i := range ifs {
			addrs, err := i.Addrs()
			check(err)
			for _, a := range addrs {
				if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() {
					fmt.Printf("%s %s %s\n", i.Name, n, i.HardwareAddr)
				}
			}
		}
	case "serve":
		// A TCP server that answers each connection with who it is and
		// who it sees, then closes; prints "listening" once ready.
		ln, err := net.Listen("tcp", ":"+arg(args, 0))
		check(err)
		fmt.Println("listening")
		host, _ := os.Hostname()
		for {
			c, err := ln.Accept()
			check(err)
			_, _ = fmt.Fprintf(c, "hello from %s to %s\n", host, c.RemoteAddr())
			_ = c.Close()
		}
	case "dial":
		// Connect to ADDR and print what the server says.
		c, err := net.DialTimeout("tcp", arg(args, 0), 5*time.Second)
		check(err)
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		b, err := io.ReadAll(c)
		check(err)
		fmt.Print(string(b))
	case "resolve":
		addrs, err := net.LookupHost(arg(args, 0))
		check(err)
		fmt.Println(strings.Join(addrs, " "))
	default:
		fail("unknown command " + os.Args[1])
	}
}

// report prints "ok" or the errno's name, and always exits 0, so tests can
// tell a refused syscall from a probe failure.
func ttyFacts() {
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, 0, syscall.TCGETS, uintptr(unsafe.Pointer(&syscall.Termios{})))
	fmt.Printf("isatty=%t\n", e == 0)
	name, err := os.Readlink("/proc/self/fd/0")
	check(err)
	fmt.Printf("name=%s\n", name)
	var st syscall.Stat_t
	exists := syscall.Stat(name, &st) == nil
	fmt.Printf("exists=%t\n", exists)
	if exists {
		fmt.Printf("owner=%d\n", st.Uid)
	}
	out1, _ := os.Readlink("/proc/self/fd/1")
	out2, _ := os.Readlink("/proc/self/fd/2")
	fmt.Printf("stdio-same=%t\n", out1 == name && out2 == name)
	f, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	fmt.Printf("ctty=%t\n", err == nil)
	if err == nil {
		_ = f.Close()
	}
	sid, _, _ := syscall.RawSyscall(syscall.SYS_GETSID, 0, 0, 0)
	fmt.Printf("leader=%t\n", int(sid) == os.Getpid())
	var fg int32
	_, _, e = syscall.Syscall(syscall.SYS_IOCTL, 0, syscall.TIOCGPGRP, uintptr(unsafe.Pointer(&fg)))
	fmt.Printf("foreground=%t\n", e == 0 && int(fg) == syscall.Getpgrp())
	var ws [4]uint16
	_, _, e = syscall.Syscall(syscall.SYS_IOCTL, 0, syscall.TIOCGWINSZ, uintptr(unsafe.Pointer(&ws)))
	if e == 0 {
		fmt.Printf("size=%dx%d\n", ws[0], ws[1])
	}
}

func report(err error) {
	if err == nil {
		fmt.Println("ok")
		return
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		switch errno {
		case syscall.EPERM:
			fmt.Println("EPERM")
		case syscall.ENOSYS:
			fmt.Println("ENOSYS")
		default:
			fmt.Println("errno", int(errno))
		}
		return
	}
	fmt.Println("error", err)
}

func arg(args []string, i int) string {
	if i >= len(args) {
		fail("missing argument")
	}
	return args[i]
}

func check(err error) {
	if err != nil {
		fail(err.Error())
	}
}

func fail(msg string) {
	fmt.Fprintln(os.Stderr, "probe:", msg)
	os.Exit(3)
}

// zombies counts processes in state Z.
func zombies() int {
	entries, err := os.ReadDir("/proc")
	check(err)
	n := 0
	for _, e := range entries {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		b, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue
		}
		// pid (comm) S ...: the state follows the last ')'.
		if i := strings.LastIndexByte(string(b), ')'); i >= 0 && i+2 < len(b) && b[i+2] == 'Z' {
			n++
		}
	}
	return n
}
