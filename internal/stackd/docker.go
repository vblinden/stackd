package stackd

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type pair struct{ Key, Value string }

type portMap struct{ Host, Container int }

// DockerSpec describes a service container.
type DockerSpec struct {
	Image   string
	Ports   []portMap
	Env     []pair
	Volumes []pair // host path => container path
	Command []string
	Restart string
}

// Docker drives the docker CLI.
type Docker struct{ Binary string }

func (d Docker) name(i Instance) string { return "stackd-" + i.Service + "-" + i.Name }

func (d Docker) binary() (string, error) {
	if d.Binary != "" {
		return d.Binary, nil
	}
	for _, c := range []string{os.Getenv("DOCKER_BINARY"), "/usr/local/bin/docker", "/opt/homebrew/bin/docker", "/usr/bin/docker", which("docker")} {
		if c != "" && isExecutable(c) {
			return c, nil
		}
	}
	return "", errors.New("Docker is not installed. Install Docker Desktop or set runtime back to native with: stackd runtime native")
}

func (d Docker) call(args ...string) result {
	bin, err := d.binary()
	if err != nil {
		return result{stderr: err.Error(), err: err}
	}
	return quickRun(append([]string{bin}, args...)...)
}

func (d Docker) must(args ...string) error {
	if r := d.call(args...); !r.ok() {
		return r.message("Command failed.")
	}
	return nil
}

func (d Docker) available() bool     { _, err := d.binary(); return err == nil }
func (d Docker) daemonRunning() bool { return d.call("info").ok() }

func (d Docker) assertReady() error {
	if _, err := d.binary(); err != nil {
		return err
	}
	if !d.daemonRunning() {
		return errors.New("Docker is installed but the daemon is not running. Open Docker Desktop and try again.")
	}
	return nil
}

func (d Docker) exists(i Instance) bool {
	return d.call("inspect", "--format", "{{.Id}}", d.name(i)).ok()
}

func (d Docker) running(i Instance) bool {
	r := d.call("inspect", "--format", "{{.State.Running}}", d.name(i))
	return r.ok() && strings.TrimSpace(r.stdout) == "true"
}

func (d Docker) start(i Instance, spec DockerSpec) error {
	if err := d.assertReady(); err != nil {
		return err
	}
	if d.running(i) {
		return errors.New("Service is already running.")
	}
	for _, v := range spec.Volumes {
		if err := mkdirs(v.Key); err != nil {
			return err
		}
	}
	if d.exists(i) {
		if err := d.must("start", d.name(i)); err != nil {
			return err
		}
		if err := d.setRestartPolicy(i, spec.Restart); err != nil {
			return err
		}
		return d.waitUntilReady(i, 45*time.Second)
	}
	command, err := d.runCommand(i, spec)
	if err != nil {
		return err
	}
	if err := runOrFail(defaultTimeout, command...); err != nil {
		return err
	}
	return d.waitUntilReady(i, 45*time.Second)
}

func (d Docker) stop(i Instance) error {
	if !d.available() || !d.exists(i) || !d.running(i) {
		return nil
	}
	return d.must("stop", d.name(i))
}

func (d Docker) remove(i Instance) error {
	if !d.available() || !d.exists(i) {
		return nil
	}
	return d.must("rm", "-f", d.name(i))
}

func (d Docker) setRestartPolicy(i Instance, policy string) error {
	if !d.available() || !d.exists(i) {
		return nil
	}
	return d.must("update", "--restart", policy, d.name(i))
}

func (d Docker) logsCommand(i Instance, follow bool) ([]string, error) {
	bin, err := d.binary()
	command := []string{bin, "logs"}
	if follow {
		command = append(command, "--follow")
	}
	return append(command, d.name(i)), err
}

func (d Docker) runCommand(i Instance, spec DockerSpec) ([]string, error) {
	bin, err := d.binary()
	restart := spec.Restart
	if restart == "" {
		restart = "no"
	}
	command := []string{bin, "run", "-d", "--name", d.name(i),
		"--label", "com.stackd.managed=1",
		"--label", "com.stackd.instance=" + i.ID(),
		"--restart", restart}
	for _, p := range spec.Ports {
		command = append(command, "-p", bindAddress+":"+strconv.Itoa(p.Host)+":"+strconv.Itoa(p.Container))
	}
	for _, e := range spec.Env {
		command = append(command, "-e", e.Key+"="+e.Value)
	}
	for _, v := range spec.Volumes {
		command = append(command, "-v", v.Key+":"+v.Value)
	}
	command = append(command, spec.Image)
	return append(command, spec.Command...), err
}

func (d Docker) waitUntilReady(i Instance, timeout time.Duration) error {
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); {
		if !d.running(i) {
			return fmt.Errorf("Docker container %s exited before it became ready.%s", d.name(i), d.recentLogs(i))
		}
		if portOpen(i.Port, 200*time.Millisecond) {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("Timed out waiting for %s to accept connections on %s:%d.%s", i.ID(), bindAddress, i.Port, d.recentLogs(i))
}

func (d Docker) recentLogs(i Instance) string {
	r := d.call("logs", "--tail", "40", d.name(i))
	logs := strings.TrimSpace(strings.TrimSpace(r.stdout) + "\n" + strings.TrimSpace(r.stderr))
	if logs == "" {
		return ""
	}
	return "\n" + logs
}
