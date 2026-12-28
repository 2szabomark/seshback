package main

import (
	"bytes"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
)

const platformSupported = true

// Proc identifies a process; Started guards against pid reuse.
type Proc struct {
	Pid, Parent int
	Started     string
	Argv        []string
}

func readProc(pid int) (Proc, error) {
	dir := "/proc/" + strconv.Itoa(pid)
	st, err := os.ReadFile(dir + "/stat")
	if err != nil {
		return Proc{}, err
	}
	i := bytes.LastIndexByte(st, ')') // the command name may contain spaces
	f := strings.Fields(string(st[i+1:]))
	if i < 0 || len(f) < 20 {
		return Proc{}, errors.New("unexpected /proc stat format")
	}
	if f[0] == "Z" || f[0] == "X" {
		return Proc{}, os.ErrNotExist
	}
	p := Proc{Pid: pid, Started: f[19]}
	p.Parent, _ = strconv.Atoi(f[1])
	if cl, err := os.ReadFile(dir + "/cmdline"); err == nil && len(cl) > 0 {
		p.Argv = strings.Split(strings.TrimSuffix(string(cl), "\x00"), "\x00")
	}
	return p, nil
}

func procCwd(pid int) string {
	d, _ := os.Readlink("/proc/" + strconv.Itoa(pid) + "/cwd")
	return d
}

var bootID = sync.OnceValue(func() string {
	b, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(b))
})
