package stackd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func dirOf(path string) string { return filepath.Dir(path) }

type result struct {
	stdout, stderr string
	err            error
}

func (r result) ok() bool { return r.err == nil }

// message is the most useful description of a failed command.
func (r result) message(fallback string) error {
	for _, s := range []string{r.stderr, r.stdout} {
		if s = strings.TrimSpace(s); s != "" {
			return errors.New(s)
		}
	}
	return errors.New(fallback)
}

func run(timeout time.Duration, args ...string) result {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var out, errOut strings.Builder
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Stdout, cmd.Stderr = &out, &errOut
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	if err != nil && errOut.Len() == 0 && out.Len() == 0 {
		errOut.WriteString(err.Error())
	}
	return result{out.String(), errOut.String(), err}
}

const defaultTimeout = 5 * time.Minute

func quickRun(args ...string) result { return run(defaultTimeout, args...) }

func runOrFail(timeout time.Duration, args ...string) error {
	if r := run(timeout, args...); !r.ok() {
		return r.message("Command failed.")
	}
	return nil
}

// runLogged writes output to logFile and summarizes it on failure.
func runLogged(timeout time.Duration, logFile string, args ...string) error {
	if err := mkdirs(dirOf(logFile)); err != nil {
		return err
	}
	handle, err := os.Create(logFile)
	if err != nil {
		return fmt.Errorf("Unable to write log file %s", logFile)
	}
	defer handle.Close()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Stdout, cmd.Stderr = handle, handle
	if cmd.Run() == nil {
		return nil
	}
	return summarizeLogFailure(logFile, args)
}

var errorLine = regexp.MustCompile(`error:|Error:|CMake Error|^make: \*\*\*|FAILED:`)

func summarizeLogFailure(logFile string, args []string) error {
	data, err := os.ReadFile(logFile)
	if err != nil || len(data) == 0 {
		return errors.New("Command failed. See " + logFile)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	var found []string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if !errorLine.MatchString(line) || strings.Contains(line, "nullability") ||
			strings.Contains(line, "_Nonnull") || strings.Contains(line, "_Nullable") {
			continue
		}
		if found = append(found, line); len(found) == 8 {
			break
		}
	}
	if len(found) == 0 {
		found = lines[max(0, len(lines)-20):]
	}
	return fmt.Errorf("Command failed (%s).\n%s\nFull log: %s",
		strings.Join(args[:min(4, len(args))], " "), strings.Join(found, "\n"), logFile)
}

func which(name string) string {
	path, err := exec.LookPath(name)
	if err != nil {
		return ""
	}
	return path
}

type pidMeta struct {
	PID     int    `json:"pid"`
	Command string `json:"command,omitempty"`
}

var decimal = regexp.MustCompile(`^\d+$`)

func readPIDFile(path string) (pidMeta, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return pidMeta{}, false
	}
	contents := strings.TrimSpace(string(data))
	var meta pidMeta
	if json.Unmarshal(data, &meta) == nil && meta.PID > 0 {
		return meta, true
	}
	if decimal.MatchString(contents) {
		if pid, err := strconv.Atoi(contents); err == nil && pid > 0 {
			return pidMeta{PID: pid}, true
		}
	}
	return pidMeta{}, false
}

func pidExists(pid int) bool { return pid > 0 && syscall.Kill(pid, 0) == nil }

func processMatches(pid int, command string) bool {
	r := run(5*time.Second, "ps", "-p", strconv.Itoa(pid), "-o", "command=")
	return command != "" && r.ok() && strings.Contains(r.stdout, command)
}

// processRunning reports liveness and removes stale PID files.
func processRunning(pidFile string) bool {
	meta, ok := readPIDFile(pidFile)
	// Without a stored command a live PID counts as running, but is never signalled.
	if ok && pidExists(meta.PID) && (meta.Command == "" || processMatches(meta.PID, meta.Command)) {
		return true
	}
	os.Remove(pidFile)
	return false
}

// startProcess launches a detached background service.
func startProcess(command []string, pidFile, logFile string, env ...string) error {
	if processRunning(pidFile) {
		return errors.New("Service is already running.")
	}
	if err := mkdirs(dirOf(logFile)); err != nil {
		return err
	}
	log, err := os.OpenFile(logFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer log.Close()

	// Prefer background QoS on macOS so idle services are gentle on battery.
	args := command
	if isExecutable("/usr/bin/taskpolicy") {
		args = append([]string{"nice", "-n", "10", "/usr/bin/taskpolicy", "-c", "background"}, command...)
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdout, cmd.Stderr = log, log
	cmd.Env = append(os.Environ(), env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("Failed to start process: %w", err)
	}
	pid := cmd.Process.Pid
	go cmd.Wait() // reap if it exits while stackd is still running

	data, err := json.Marshal(pidMeta{pid, command[0]})
	if err != nil {
		return err
	}
	return os.WriteFile(pidFile, append(data, '\n'), 0o644)
}

// stopProcess terminates the process only when ownership can be proven.
func stopProcess(pidFile string) error {
	meta, ok := readPIDFile(pidFile)
	alive := func() bool { return pidExists(meta.PID) && processMatches(meta.PID, meta.Command) }
	if ok && meta.Command != "" && alive() {
		if err := syscall.Kill(meta.PID, syscall.SIGTERM); err != nil {
			return err
		}
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline) && alive(); {
			time.Sleep(100 * time.Millisecond)
		}
		if alive() {
			syscall.Kill(meta.PID, syscall.SIGKILL)
		}
	}
	os.Remove(pidFile)
	return nil
}
