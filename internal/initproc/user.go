package initproc

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// Identity is the resolved user a container process runs as.
type Identity struct {
	UID, GID int
	Groups   []int // supplementary groups
	Home     string
}

// passwdEntry is one /etc/passwd line.
type passwdEntry struct {
	name     string
	uid, gid int
	home     string
}

type groupEntry struct {
	name    string
	gid     int
	members []string
}

func parsePasswd(r io.Reader) []passwdEntry {
	var out []passwdEntry
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		f := strings.Split(sc.Text(), ":")
		if len(f) < 7 || strings.HasPrefix(f[0], "#") {
			continue
		}
		uid, err1 := strconv.Atoi(f[2])
		gid, err2 := strconv.Atoi(f[3])
		if err1 != nil || err2 != nil {
			continue
		}
		out = append(out, passwdEntry{name: f[0], uid: uid, gid: gid, home: f[5]})
	}
	return out
}

func parseGroup(r io.Reader) []groupEntry {
	var out []groupEntry
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		f := strings.Split(sc.Text(), ":")
		if len(f) < 4 || strings.HasPrefix(f[0], "#") {
			continue
		}
		gid, err := strconv.Atoi(f[2])
		if err != nil {
			continue
		}
		var members []string
		if f[3] != "" {
			members = strings.Split(f[3], ",")
		}
		out = append(out, groupEntry{name: f[0], gid: gid, members: members})
	}
	return out
}

// ResolveUser resolves a Docker-style user spec ("", "name", "uid",
// "name:group", "uid:gid") against passwd and group content. Either reader
// may be nil when the file does not exist; numeric ids then still work.
func ResolveUser(spec string, passwd, group io.Reader) (Identity, error) {
	var users []passwdEntry
	var groups []groupEntry
	if passwd != nil {
		users = parsePasswd(passwd)
	}
	if group != nil {
		groups = parseGroup(group)
	}
	if spec == "" {
		spec = "0"
	}
	userPart, groupPart, hasGroup := strings.Cut(spec, ":")

	id := Identity{Home: "/"}
	var userName string
	if uid, err := strconv.Atoi(userPart); err == nil {
		if uid < 0 {
			return Identity{}, fmt.Errorf("invalid uid %d", uid)
		}
		id.UID, id.GID = uid, uid
		if uid == 0 {
			id.GID, id.Home = 0, "/root"
		}
		for _, u := range users {
			if u.uid == uid {
				id.GID, id.Home, userName = u.gid, u.home, u.name
				break
			}
		}
	} else {
		found := false
		for _, u := range users {
			if u.name == userPart {
				id.UID, id.GID, id.Home, userName, found = u.uid, u.gid, u.home, u.name, true
				break
			}
		}
		if !found {
			return Identity{}, fmt.Errorf("unable to find user %s: no matching entries in passwd file", userPart)
		}
	}

	if hasGroup {
		if gid, err := strconv.Atoi(groupPart); err == nil {
			if gid < 0 {
				return Identity{}, fmt.Errorf("invalid gid %d", gid)
			}
			id.GID = gid
		} else {
			found := false
			for _, g := range groups {
				if g.name == groupPart {
					id.GID, found = g.gid, true
					break
				}
			}
			if !found {
				return Identity{}, fmt.Errorf("unable to find group %s: no matching entries in group file", groupPart)
			}
		}
	} else if userName != "" {
		// Supplementary groups only when no explicit group was asked for.
		for _, g := range groups {
			for _, m := range g.members {
				if m == userName && g.gid != id.GID {
					id.Groups = append(id.Groups, g.gid)
				}
			}
		}
	}
	if id.Home == "" {
		id.Home = "/"
	}
	return id, nil
}

// ResolveUserInRoot reads /etc/passwd and /etc/group of the current root.
func ResolveUserInRoot(spec string) (Identity, error) {
	var passwd, group io.Reader
	if f, err := os.Open("/etc/passwd"); err == nil {
		defer func() { _ = f.Close() }()
		passwd = f
	}
	if f, err := os.Open("/etc/group"); err == nil {
		defer func() { _ = f.Close() }()
		group = f
	}
	return ResolveUser(spec, passwd, group)
}
