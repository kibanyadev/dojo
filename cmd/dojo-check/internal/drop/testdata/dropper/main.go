//go:build linux

// Command dropper locks goroutines onto threads, drops privilege with drop.Drop and prints every
// thread's credentials, then tries a read and a write as the dropped user.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"

	"golang.org/x/sys/unix"

	"github.com/kibanyadev/dojo/cmd/dojo-check/internal/drop"
)

type report struct {
	Threads []map[string]string `json:"threads"`
	Read    string              `json:"read"`
	Write   string              `json:"write"`
	DropErr string              `json:"drop_err"`
	Spawned int                 `json:"spawned"`
}

func main() {
	secret, dir := os.Args[1], os.Args[2]
	const n = 8
	var ready, done sync.WaitGroup
	ready.Add(n)
	done.Add(1)
	for range n {
		go func() {
			runtime.LockOSThread()
			ready.Done()
			done.Wait()
		}()
	}
	ready.Wait()
	var r report
	r.Spawned = n
	if err := drop.Drop(); err != nil {
		r.DropErr = err.Error()
	}
	tasks, err := drop.Threads()
	if err != nil {
		r.DropErr += " threads: " + err.Error()
	}
	for _, status := range tasks {
		m := map[string]string{}
		for _, line := range strings.Split(status, "\n") {
			k, v, ok := strings.Cut(line, ":")
			if ok {
				m[k] = strings.TrimSpace(v)
			}
		}
		r.Threads = append(r.Threads, m)
	}
	r.Read = try(func() error {
		fd, err := unix.Open(secret, unix.O_RDONLY, 0)
		if err == nil {
			unix.Close(fd)
		}
		return err
	})
	r.Write = try(func() error {
		fd, err := unix.Open(dir+"/new", unix.O_WRONLY|unix.O_CREAT, 0o600)
		if err == nil {
			unix.Close(fd)
		}
		return err
	})
	done.Done()
	_ = json.NewEncoder(os.Stdout).Encode(r)
}

func try(f func() error) string {
	if err := f(); err != nil {
		return fmt.Sprint(err)
	}
	return "ok"
}
