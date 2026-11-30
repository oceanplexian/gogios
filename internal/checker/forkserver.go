package checker

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// ErrCheckTimeout is returned by Run when the in-flight check exceeded its
// timeout. The persistent shell worker stays alive — only the subshell
// running the check is killed — so the same worker can serve the next check.
var ErrCheckTimeout = errors.New("check timed out")

// shellScript is the bash loop that each persistent shell worker runs.
// `set -m` (monitor mode / job control) makes every backgrounded job a
// process-group leader (pgid == pid), so the Go side can SIGKILL just that
// pgrp on timeout without disturbing the long-lived worker. The subshell's
// PID is written to fd 3 (a dedicated control pipe) before wait(), so the
// timeout can target the in-flight check immediately. After wait() returns,
// a newline followed by the sentinel line carries the subshell's exit status and the worker loops
// to the next command.
//
// Most checks run inside a fresh PID namespace via util-linux `unshare`.
// When SIGKILL hits the subshell's pgroup on timeout, unshare (and the
// shell it forked inside the namespace) die, and the kernel atomically
// tears down the namespace — every plugin descendant dies and is reaped
// inside the namespace. No reparenting to PID 1, no orphan zombies.
//
// Process inventory checks need to see the daemon PID namespace.
// Raw ICMP tools also run in that namespace. fping and ping derive the ICMP echo ID
// from their PID. Giving every concurrent check an independent PID namespace
// makes them reuse the same small PID and therefore the same echo ID on the
// shared network namespace. Replies then leak between checks, so an
// unreachable target can be reported UP. Those commands run in gogios's PID
// namespace, where their PIDs are unique; job-control process groups still
// provide the same timeout cleanup.
//
// We use the C `unshare` binary rather than rolling our own Go shim
// because forking from a Go process is expensive (large mm → page-table
// copy contends on mmap_lock under load); unshare is ~85 KB and forks
// near-instantly. If unshare isn't installed we fall back to plain eval.
//
// bash (not /bin/sh) is required because dash refuses to enable job control
// without a controlling terminal.
const shellScript = `set -m
s="$1"
spawn_shared_pid() { ( eval "$1" ) </dev/null 2>&1 3>&- & }
if [ -x /usr/bin/unshare ]; then
  spawn_pidns() { ( exec /usr/bin/unshare --pid --fork /bin/sh -c "$1" ) </dev/null 2>&1 3>&- & }
else
  spawn_pidns() { ( eval "$1" ) </dev/null 2>&1 3>&- & }
fi
while IFS=$'\t' read -r mode c; do
  if [ "$mode" = shared-pid ]; then
    spawn_shared_pid "$c"
  else
    spawn_pidns "$c"
  fi
  pid=$!
  printf '%d\n' "$pid" >&3
  wait "$pid" 2>/dev/null
  printf '\n%s %d\n' "$s" $?
done`

var sharedPIDExecutables = map[string]struct{}{
	"check_fping": {},
	"check_icmp":  {},
	"check_ping":  {},
	"check_procs": {},
	"fping":       {},
	"fping6":      {},
	"ping":        {},
	"ping6":       {},
}

// requiresSharedPIDNamespace reports whether a command needs the daemon PID
// namespace for process inventory or unique ICMP echo IDs. It deliberately
// scans every shell word so wrappers such as timeout, sudo, and env are safe.
// A false positive only gives up PID-namespace isolation for that check; its
// process group still provides bounded timeout cleanup.
func requiresSharedPIDNamespace(command string) bool {
	for _, field := range strings.Fields(command) {
		field = strings.Trim(field, "\\\"'();|&")
		if _, ok := sharedPIDExecutables[filepath.Base(field)]; ok {
			return true
		}
	}
	return false
}

// shellWorker manages a persistent bash process with a control pipe for
// process-group IDs and a separate output pipe for check results.
type shellWorker struct {
	cmd      *exec.Cmd
	stdin    *os.File
	stdout   *bufio.Scanner
	outFile  *os.File
	ctl      *bufio.Reader
	ctlFile  *os.File
	sentinel string
	alive    bool
}

// newShellWorker starts a persistent bash process running the read-eval loop.
func newShellWorker(sentinel string) (*shellWorker, error) {
	ctlR, ctlW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("ctl pipe: %w", err)
	}

	cmd := exec.Command("/bin/bash", "-c", shellScript, "--", sentinel)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.ExtraFiles = []*os.File{ctlW} // becomes fd 3 in the child

	stdin, err := cmd.StdinPipe()
	if err != nil {
		ctlR.Close()
		ctlW.Close()
		return nil, fmt.Errorf("stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		ctlR.Close()
		ctlW.Close()
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		stdin.Close()
		ctlR.Close()
		ctlW.Close()
		return nil, fmt.Errorf("start shell: %w", err)
	}

	// Close our copy of the write end — the child has its own.
	ctlW.Close()

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024) // up to 1MB lines

	return &shellWorker{
		cmd:      cmd,
		stdin:    stdin.(*os.File),
		stdout:   scanner,
		outFile:  stdout.(*os.File),
		ctl:      bufio.NewReader(ctlR),
		ctlFile:  ctlR,
		sentinel: sentinel,
		alive:    true,
	}, nil
}

// Run enforces a deadline on the entire exchange, including the worker's
// acknowledgement and completion frame. Killing a plugin alone cannot
// unblock a reader if the worker lost the frame or never reaped the plugin.
func (sw *shellWorker) Run(command string, timeout time.Duration) (string, int, error) {
	if !sw.alive {
		return "", -1, fmt.Errorf("shell worker is dead")
	}

	deadline := time.Now().Add(timeout)
	// Give bash a short window to reap a killed plugin and report its status.
	const reapGrace = time.Second
	if err := sw.stdin.SetWriteDeadline(deadline); err != nil {
		return sw.fail(0, err)
	}
	if err := sw.ctlFile.SetReadDeadline(deadline); err != nil {
		return sw.fail(0, err)
	}
	if err := sw.outFile.SetReadDeadline(deadline.Add(reapGrace)); err != nil {
		return sw.fail(0, err)
	}

	mode := "pidns"
	if requiresSharedPIDNamespace(command) {
		mode = "shared-pid"
	}
	if _, err := fmt.Fprintf(sw.stdin, "%s\t%s\n", mode, command); err != nil {
		return sw.fail(0, fmt.Errorf("write command: %w", err))
	}
	pidLine, err := sw.ctl.ReadString('\n')
	if err != nil {
		return sw.fail(0, fmt.Errorf("read subshell pid: %w", err))
	}
	pid, err := strconv.Atoi(strings.TrimSpace(pidLine))
	if err != nil || pid <= 0 {
		return sw.fail(0, fmt.Errorf("invalid subshell pid %q", pidLine))
	}

	killed := make(chan struct{})
	timer := time.AfterFunc(time.Until(deadline), func() {
		syscall.Kill(-pid, syscall.SIGKILL)
		close(killed)
	})
	var output strings.Builder
	var previous string
	havePrevious := false
	sentinelPrefix := sw.sentinel + " "
	for sw.stdout.Scan() {
		line := sw.stdout.Text()
		if strings.HasPrefix(line, sentinelPrefix) {
			timedOut := !timer.Stop()
			if timedOut {
				<-killed
			}
			code, err := strconv.Atoi(strings.TrimPrefix(line, sentinelPrefix))
			if err != nil {
				return sw.fail(pid, fmt.Errorf("invalid check completion frame"))
			}
			// A blank line immediately before the sentinel is the separator
			// emitted by bash when the plugin ended with a newline.
			if previous != "" {
				appendOutput(&output, previous, output.Len() > 0)
			}
			if timedOut {
				return output.String(), 2, ErrCheckTimeout
			}
			return output.String(), code, nil
		}
		if havePrevious {
			appendOutput(&output, previous, output.Len() > 0)
		}
		previous, havePrevious = line, true
	}

	if !timer.Stop() {
		<-killed
	}
	err = sw.stdout.Err()
	if err == nil {
		err = errors.New("shell closed output before check completion")
	}
	return sw.fail(pid, err)
}

func appendOutput(output *strings.Builder, line string, separator bool) {
	if separator && output.Len() < 8192 {
		output.WriteByte('\n')
	}
	output.WriteString(line[:min(len(line), 8192-output.Len())])
}

func (sw *shellWorker) fail(pid int, err error) (string, int, error) {
	if pid > 0 {
		syscall.Kill(-pid, syscall.SIGKILL)
	}
	sw.Close()
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return "", 2, ErrCheckTimeout
	}
	return "", -1, err
}

// Close kills the worker's process group and waits for cleanup.
func (sw *shellWorker) Close() {
	if !sw.alive {
		return
	}
	sw.alive = false
	sw.ctlFile.Close()
	syscall.Kill(-sw.cmd.Process.Pid, syscall.SIGKILL)
	sw.cmd.Wait() // closes the stdin and stdout pipes
}
