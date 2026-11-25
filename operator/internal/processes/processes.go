// Package processes reaps orphan subprocesses while leaving active exec.Cmd waits alone.
package processes

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var mu sync.Mutex
var active = map[int]bool{}

func Start(cmd *exec.Cmd) error {
	mu.Lock()
	defer mu.Unlock()
	if err := cmd.Start(); err != nil {
		return err
	}
	active[cmd.Process.Pid] = true
	return nil
}
func Wait(cmd *exec.Cmd) error {
	err := cmd.Wait()
	mu.Lock()
	delete(active, cmd.Process.Pid)
	mu.Unlock()
	return err
}
func Run(cmd *exec.Cmd) error {
	if err := Start(cmd); err != nil {
		return err
	}
	return Wait(cmd)
}
func Reap(ctx context.Context) {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			threads, _ := filepath.Glob("/proc/self/task/*/children")
			for _, path := range threads {
				data, err := os.ReadFile(path)
				if err != nil {
					continue
				}
				for _, value := range strings.Fields(string(data)) {
					pid, err := strconv.Atoi(value)
					if err != nil {
						continue
					}
					mu.Lock()
					if !active[pid] {
						var status syscall.WaitStatus
						_, _ = syscall.Wait4(pid, &status, syscall.WNOHANG, nil)
					}
					mu.Unlock()
				}
			}
		}
	}
}
