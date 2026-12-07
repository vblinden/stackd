package stackd

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var instanceName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,62}$`)

// Options holds per-instance settings. Older registries written by PHP encode
// an empty set as [], which is accepted too.
type Options map[string]any

// UnmarshalJSON accepts an object or an empty array.
func (o *Options) UnmarshalJSON(data []byte) error {
	if string(data) == "[]" || string(data) == "null" {
		*o = Options{}
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		return err
	}
	*o = m
	return nil
}

// Instance is one managed service.
type Instance struct {
	Service   string  `json:"service"`
	Name      string  `json:"name"`
	Port      int     `json:"port"`
	Version   string  `json:"version"`
	Options   Options `json:"options"`
	CreatedAt string  `json:"created_at"`
	Runtime   string  `json:"runtime"`
}

// normalize validates the instance and fills in defaults.
func (i Instance) normalize() (Instance, error) {
	if !instanceName.MatchString(i.Name) {
		return i, errors.New("Instance names must be 1-63 characters and contain only letters, numbers, hyphens, and underscores.")
	}
	if i.Runtime == "" {
		i.Runtime = runtimeNative
	}
	if i.Runtime != runtimeNative && i.Runtime != runtimeDocker {
		return i, errors.New("Instance runtime must be native or docker.")
	}
	if i.CreatedAt == "" {
		i.CreatedAt = now()
	}
	if i.Options == nil {
		i.Options = Options{}
	}
	return i, nil
}

func now() string { return time.Now().Format("2006-01-02T15:04:05-07:00") }

// ID is the service:name identifier.
func (i Instance) ID() string     { return i.Service + ":" + i.Name }
func (i Instance) isDocker() bool { return i.Runtime == runtimeDocker }

func (i Instance) str(key, fallback string) string {
	if v, ok := i.Options[key]; ok && v != nil {
		return fmt.Sprint(v)
	}
	return fallback
}

func (i Instance) num(key string, fallback int) int {
	switch v := i.Options[key].(type) {
	case int:
		return v
	case float64:
		return int(v)
	case string:
		n, _ := strconv.Atoi(v)
		return n
	}
	return fallback
}

func (i Instance) webPort() int     { return i.num("web_port", i.Port+7000) }
func (i Instance) consolePort() int { return i.num("console_port", i.Port+1) }

// Repository persists the instance registry.
type Repository struct{ paths Paths }

type registryFile struct {
	Instances []Instance `json:"instances"`
}

// All returns every registered instance.
func (r Repository) All() ([]Instance, error) {
	if err := r.paths.ensureHome(); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(r.paths.registry())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var file registryFile
	if len(strings.TrimSpace(string(data))) > 0 {
		if err := json.Unmarshal(data, &file); err != nil {
			return nil, fmt.Errorf("Unable to read instance registry at %s: %w", r.paths.registry(), err)
		}
	}
	for n := range file.Instances {
		if file.Instances[n], err = file.Instances[n].normalize(); err != nil {
			return nil, err
		}
	}
	return file.Instances, nil
}

// synchronized runs fn while holding an exclusive registry lock.
func (r Repository) synchronized(fn func() error) error {
	if err := r.paths.ensureHome(); err != nil {
		return err
	}
	lock, err := os.OpenFile(r.paths.Home+"/registry.lock", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return errors.New("Unable to lock the instance registry.")
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return errors.New("Unable to lock the instance registry.")
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	return fn()
}

func (r Repository) find(service, name string) (Instance, bool, error) {
	all, err := r.All()
	for _, i := range all {
		if i.Service == service && i.Name == name {
			return i, true, nil
		}
	}
	return Instance{}, false, err
}

// defaultFor prefers the instance named "default", else the first one.
func (r Repository) defaultFor(service string) (Instance, bool, error) {
	all, err := r.All()
	var first Instance
	found := false
	for _, i := range all {
		if i.Service != service {
			continue
		}
		if i.Name == "default" {
			return i, true, nil
		}
		if !found {
			first, found = i, true
		}
	}
	return first, found, err
}

// Save inserts or replaces an instance.
func (r Repository) Save(instance Instance) error {
	instance, err := instance.normalize()
	if err != nil {
		return err
	}
	all, err := r.All()
	if err != nil {
		return err
	}
	n := slices.IndexFunc(all, func(i Instance) bool { return i.ID() == instance.ID() })
	if n >= 0 {
		all[n] = instance
	} else {
		all = append(all, instance)
	}
	if err := writeJSON(r.paths.registry(), registryFile{all}); err != nil {
		return err
	}
	if err := mkdirs(r.paths.data(instance), r.paths.logs(instance)); err != nil {
		return err
	}
	return writeJSON(r.paths.instance(instance)+"/metadata.json", instance)
}

// Delete removes an instance and its data.
func (r Repository) Delete(service, name string) error {
	if !instanceName.MatchString(name) || !slices.Contains(serviceTypes, service) {
		return fmt.Errorf("Refusing to delete invalid instance [%s:%s].", service, name)
	}
	all, err := r.All()
	if err != nil {
		return err
	}
	all = slices.DeleteFunc(all, func(i Instance) bool { return i.Service == service && i.Name == name })
	if all == nil {
		all = []Instance{}
	}
	if err := writeJSON(r.paths.registry(), registryFile{all}); err != nil {
		return err
	}
	return os.RemoveAll(r.paths.instance(Instance{Service: service, Name: name}))
}

func (r Repository) isPortAvailable(port int) bool {
	if port < 1024 || port > 65535 {
		return false
	}
	all, err := r.All()
	if err != nil {
		return false
	}
	for _, i := range all {
		if i.Port == port ||
			(i.Service == "mailpit" && i.webPort() == port) ||
			(i.Service == "minio" && i.consolePort() == port) {
			return false
		}
	}
	return !portOpen(port, 200*time.Millisecond)
}

func portOpen(port int, timeout time.Duration) bool {
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(bindAddress, strconv.Itoa(port)), timeout)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// writeJSON writes atomically via a temporary file.
func writeJSON(path string, value any) error {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "    ")
	if err := enc.Encode(value); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dirOf(path), "*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString(b.String())
	if err = errors.Join(err, tmp.Chmod(0o644), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Settings is the user-level stackd configuration.
type Settings struct{ paths Paths }

func (s Settings) read() map[string]any {
	data := map[string]any{}
	raw, err := os.ReadFile(s.paths.configFile())
	if err != nil || json.Unmarshal(raw, &data) != nil || data == nil {
		return map[string]any{"runtime": runtimeNative}
	}
	return data
}

// Runtime returns the default runtime for new instances.
func (s Settings) Runtime() (string, error) {
	value, ok := s.read()["runtime"].(string)
	if !ok {
		value = runtimeNative
	}
	return normalizeRuntime(value)
}

// SetRuntime stores the default runtime.
func (s Settings) SetRuntime(value string) error {
	value, err := normalizeRuntime(value)
	if err != nil {
		return err
	}
	if err := s.paths.ensureHome(); err != nil {
		return err
	}
	data := s.read()
	data["runtime"] = value
	return writeJSON(s.paths.configFile(), data)
}

func normalizeRuntime(value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value != runtimeNative && value != runtimeDocker {
		return "", errors.New("Runtime must be native or docker.")
	}
	return value, nil
}
