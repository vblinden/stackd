package stackd

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Manager coordinates instances, services and autostart.
type Manager struct {
	env
	repo      Repository
	settings  Settings
	autostart Autostart
	services  map[string]service
}

func newManager(paths Paths, docker Docker) Manager {
	e := env{paths, docker}
	repo := Repository{paths}
	return Manager{
		env:       e,
		repo:      repo,
		settings:  Settings{paths},
		autostart: Autostart{paths: paths, repo: repo, docker: docker, launchctl: launchctl},
		services:  newServices(e),
	}
}

func (m Manager) service(name string) (service, error) {
	s, ok := m.services[name]
	if !ok {
		return nil, fmt.Errorf("Unknown service [%s]. Available: %s", name, strings.Join(serviceOrder, ", "))
	}
	return s, nil
}

func requiredPorts(service string, port int) []int {
	switch service {
	case "mailpit":
		return []int{port, port + 7000}
	case "minio":
		return []int{port, port + 1}
	}
	return []int{port}
}

func (m Manager) portsAvailable(service string, port int) bool {
	return !slices.ContainsFunc(requiredPorts(service, port), func(p int) bool { return !m.repo.isPortAvailable(p) })
}

type createRequest struct {
	Service, Name, Version, Runtime string
	Port                            int // 0 picks the next free port
}

// Create provisions, registers and starts a new instance.
func (m Manager) Create(req createRequest) (instance Instance, err error) {
	err = m.repo.synchronized(func() error {
		instance, err = m.createLocked(req)
		return err
	})
	return instance, err
}

func (m Manager) createLocked(req createRequest) (Instance, error) {
	var none Instance
	svc, err := m.service(req.Service)
	if err != nil {
		return none, err
	}
	if req.Name == "" {
		req.Name = "default"
	}
	port := req.Port
	if port == 0 {
		for port = defaultPorts[req.Service]; !m.portsAvailable(req.Service, port); port++ {
			if port > 65535 {
				return none, errors.New("No free port was found.")
			}
		}
	}
	if !m.portsAvailable(req.Service, port) {
		return none, fmt.Errorf("Port %d (or a required companion port) is unavailable.", port)
	}
	if _, found, err := m.repo.find(req.Service, req.Name); err != nil {
		return none, err
	} else if found {
		return none, fmt.Errorf("Instance [%s:%s] already exists.", req.Service, req.Name)
	}

	options := Options{}
	switch req.Service {
	case "mailpit":
		options["web_port"] = port + 7000
	case "mysql", "mariadb":
		options = Options{"database": "laravel", "username": "root", "password": ""}
	case "postgresql":
		options = Options{"database": "laravel", "username": "laravel", "password": ""}
	case "meilisearch":
		key := make([]byte, 16)
		if _, err := rand.Read(key); err != nil {
			return none, err
		}
		options["master_key"] = hex.EncodeToString(key)
	case "minio":
		options = Options{"access_key": "stackd", "secret_key": "secretkey", "bucket": "laravel", "console_port": port + 1}
	}

	if req.Version == "" {
		req.Version = svc.versions()[0]
	}
	if req.Runtime == "" {
		if req.Runtime, err = m.settings.Runtime(); err != nil {
			return none, err
		}
	}
	instance, err := Instance{Service: req.Service, Name: req.Name, Port: port, Version: req.Version,
		Options: options, Runtime: req.Runtime}.normalize()
	if err != nil {
		return none, err
	}

	err = func() error {
		if err := m.paths.ensureHome(); err != nil {
			return err
		}
		if instance.isDocker() {
			if err := m.docker.assertReady(); err != nil {
				return err
			}
		} else {
			if err := mkdirs(m.paths.data(instance), m.paths.logs(instance)); err != nil {
				return err
			}
			if err := svc.provision(instance); err != nil {
				return err
			}
		}
		if err := m.repo.Save(instance); err != nil {
			return err
		}
		return step("Starting "+instance.ID()+"...", func() error { return m.startInstance(instance) })
	}()
	if err != nil {
		if instance.isDocker() {
			err = errors.Join(err, m.docker.remove(instance))
		}
		return none, errors.Join(err, m.repo.Delete(instance.Service, instance.Name))
	}
	return instance, nil
}

// Resolve finds the named instance, or the service default.
func (m Manager) Resolve(service, name string) (Instance, error) {
	if name != "" {
		i, found, err := m.repo.find(service, name)
		if err == nil && !found {
			err = fmt.Errorf("Instance [%s:%s] not found.", service, name)
		}
		return i, err
	}
	i, found, err := m.repo.defaultFor(service)
	if err == nil && !found {
		err = fmt.Errorf("No instance found for service [%s]. Create one with: stackd create %s", service, service)
	}
	return i, err
}

func (m Manager) isRunning(i Instance) bool {
	if i.isDocker() {
		return m.docker.running(i)
	}
	return processRunning(m.paths.pidFile(i))
}

func (m Manager) dockerSpec(i Instance) (DockerSpec, error) {
	svc, err := m.service(i.Service)
	if err != nil {
		return DockerSpec{}, err
	}
	spec := svc.dockerSpec(i)
	spec.Restart = "no"
	if slices.Contains(m.autostart.List(), i.ID()) {
		spec.Restart = "unless-stopped"
	}
	return spec, nil
}

func (m Manager) startInstance(i Instance) error {
	svc, err := m.service(i.Service)
	if err != nil {
		return err
	}
	if i.isDocker() {
		spec, err := m.dockerSpec(i)
		if err != nil {
			return err
		}
		return m.docker.start(i, spec)
	}
	if m.isRunning(i) {
		return errors.New(svc.displayName() + " is already running.")
	}
	return svc.start(i)
}

func (m Manager) stopInstance(i Instance) error {
	if i.isDocker() {
		return m.docker.stop(i)
	}
	return stopProcess(m.paths.pidFile(i))
}

func (m Manager) ensureRunning(i Instance) error {
	if m.isRunning(i) {
		return nil
	}
	return m.startInstance(i)
}

func (m Manager) restart(i Instance) error {
	if m.isRunning(i) {
		if err := m.stopInstance(i); err != nil {
			return err
		}
	}
	return m.startInstance(i)
}

func (m Manager) delete(i Instance) error {
	if m.isRunning(i) {
		if err := m.stopInstance(i); err != nil {
			return err
		}
	}
	if i.isDocker() {
		if err := m.docker.remove(i); err != nil {
			return err
		}
	}
	if err := m.repo.Delete(i.Service, i.Name); err != nil {
		return err
	}
	return m.autostart.Remove(i.Service, i.Name)
}
