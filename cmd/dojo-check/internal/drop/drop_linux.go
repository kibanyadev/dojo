package drop

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

const nobody = 65534

// capMask is CAP_DAC_READ_SEARCH (bit 2) as /proc prints it.
const capMask = "0000000000000004"

const zeroCaps = "0000000000000000"

// Drop must run before anything else reads input. Every step applies to all threads; the binary must be
// static (AllThreadsSyscall refuses a cgo binary). It returns an error unless every thread then holds
// exactly uid and gid 65534, no supplementary group, CAP_DAC_READ_SEARCH alone (no inheritable or ambient
// capability) and no_new_privs.
func Drop() error {
	// KEEPCAPS is per thread: each must hold it before setresuid or the all-thread capset diverges.
	if _, _, e := syscall.AllThreadsSyscall(syscall.SYS_PRCTL, unix.PR_SET_KEEPCAPS, 1, 0); e != 0 {
		return fmt.Errorf("keepcaps: %w", e)
	}
	if err := syscall.Setgroups(nil); err != nil {
		return fmt.Errorf("setgroups: %w", err)
	}
	if err := syscall.Setresgid(nobody, nobody, nobody); err != nil {
		return fmt.Errorf("setresgid: %w", err)
	}
	if err := syscall.Setresuid(nobody, nobody, nobody); err != nil {
		return fmt.Errorf("setresuid: %w", err)
	}
	// no_new_privs is per thread and inherited; set it on all of them before the capset.
	if _, _, e := syscall.AllThreadsSyscall(syscall.SYS_PRCTL, unix.PR_SET_NO_NEW_PRIVS, 1, 0); e != 0 {
		return fmt.Errorf("no_new_privs: %w", e)
	}
	hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	data := [2]unix.CapUserData{{Effective: 1 << unix.CAP_DAC_READ_SEARCH, Permitted: 1 << unix.CAP_DAC_READ_SEARCH}}
	_, _, e := syscall.AllThreadsSyscall(unix.SYS_CAPSET,
		uintptr(unsafe.Pointer(&hdr)), uintptr(unsafe.Pointer(&data[0])), 0) // #nosec G103 -- capset takes pointers
	runtime.KeepAlive(&hdr)
	runtime.KeepAlive(&data)
	if e != 0 {
		return fmt.Errorf("capset: %w", e)
	}
	return verify()
}

func verify() error {
	tasks, err := Threads()
	if err != nil {
		return err
	}
	ids := fmt.Sprintf("%d\t%d\t%d\t%d", nobody, nobody, nobody, nobody)
	want := map[string]string{"Uid": ids, "Gid": ids, "Groups": "", "CapEff": capMask, "CapPrm": capMask,
		"CapInh": zeroCaps, "CapAmb": zeroCaps, "NoNewPrivs": "1"}
	for _, status := range tasks {
		seen := 0
		for _, line := range strings.Split(status, "\n") {
			k, v, _ := strings.Cut(line, ":")
			if w, ok := want[k]; ok {
				if strings.TrimSpace(v) != w {
					return fmt.Errorf("a thread kept %s %q", k, strings.TrimSpace(v))
				}
				seen++
			}
		}
		if seen != len(want) {
			return errors.New("a thread status lacks a credential line")
		}
	}
	return nil
}

// Threads returns /proc/self/task/<tid>/status for every thread of the process.
func Threads() ([]string, error) {
	dir, err := unix.Open("/proc/self/task", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open tasks: %w", err)
	}
	defer func() { _ = unix.Close(dir) }()
	var names []string
	buf := make([]byte, 4096)
	for {
		n, err := unix.Getdents(dir, buf)
		if err != nil {
			return nil, fmt.Errorf("list tasks: %w", err)
		}
		if n == 0 {
			break
		}
		_, _, names = unix.ParseDirent(buf[:n], -1, names)
	}
	var out []string
	for _, tid := range names {
		fd, err := unix.Openat(dir, tid+"/status", unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if errors.Is(err, unix.ENOENT) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("open task status: %w", err)
		}
		b := make([]byte, 8192)
		n, err := unix.Read(fd, b)
		_ = unix.Close(fd)
		if err != nil || n == len(b) {
			return nil, errors.New("read task status")
		}
		out = append(out, string(b[:n]))
	}
	if len(out) == 0 {
		return nil, errors.New("no threads listed")
	}
	return out, nil
}
