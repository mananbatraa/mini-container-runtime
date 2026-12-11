// Command probe is a tiny static binary baked into the integration-test
// image. Each subcommand reports one fact about the environment it runs in,
// so tests can check namespaces, mounts and limits without a distro image.
package main

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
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
	default:
		fail("unknown command " + os.Args[1])
	}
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
