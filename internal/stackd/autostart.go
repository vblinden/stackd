package stackd

import (
	"encoding/json"
	"encoding/xml"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Autostart manages the start-at-login LaunchAgent.
type Autostart struct {
	paths     Paths
	repo      Repository
	docker    Docker
	launchctl func(action, plist string)
}

func launchctl(action, plist string) { quickRun("launchctl", action, plist) }

type autostartFile struct {
	Enabled   bool     `json:"enabled"`
	Instances []string `json:"instances"`
}

func (a Autostart) enabled() bool { return exists(a.paths.autostart()) }

// List returns the service:name entries started at login.
func (a Autostart) List() []string {
	var file autostartFile
	data, err := os.ReadFile(a.paths.autostart())
	if err != nil || json.Unmarshal(data, &file) != nil {
		return nil
	}
	return file.Instances
}

func (a Autostart) write(entries []string) error {
	if err := a.paths.ensureHome(); err != nil {
		return err
	}
	if entries == nil {
		entries = []string{}
	}
	return writeJSON(a.paths.autostart(), autostartFile{true, entries})
}

// Enable turns on start at login.
func (a Autostart) Enable() error {
	if !a.enabled() {
		if err := a.write(nil); err != nil {
			return err
		}
	}
	return a.sync()
}

// Disable removes the LaunchAgent and all entries.
func (a Autostart) Disable() error {
	for _, entry := range a.List() {
		if service, name, ok := strings.Cut(entry, ":"); ok {
			a.syncDockerRestart(service, name, "no")
		}
	}
	if exists(a.paths.plist()) {
		a.launchctl("unload", a.paths.plist())
		if err := os.Remove(a.paths.plist()); err != nil {
			return err
		}
	}
	if err := os.Remove(a.paths.autostart()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Add registers an instance for start at login.
func (a Autostart) Add(service, name string) error {
	entries := a.List()
	if key := service + ":" + name; !slices.Contains(entries, key) {
		entries = append(entries, key)
	}
	if err := a.write(entries); err != nil {
		return err
	}
	if err := a.sync(); err != nil {
		return err
	}
	a.syncDockerRestart(service, name, "unless-stopped")
	return nil
}

// Remove drops an instance from start at login.
func (a Autostart) Remove(service, name string) error {
	if !a.enabled() {
		return nil
	}
	entries := slices.DeleteFunc(a.List(), func(e string) bool { return e == service+":"+name })
	if err := a.write(entries); err != nil {
		return err
	}
	if err := a.sync(); err != nil {
		return err
	}
	a.syncDockerRestart(service, name, "no")
	return nil
}

func (a Autostart) syncDockerRestart(service, name, policy string) {
	if i, found, _ := a.repo.find(service, name); found && i.isDocker() {
		// Docker Desktop may be stopped; start at login still goes through stackd.
		_ = a.docker.setRestartPolicy(i, policy)
	}
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func stackdBinary() (string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", errors.New("Unable to resolve the stackd binary for the LaunchAgent.")
	}
	return filepath.EvalSymlinks(path)
}

func launchdPath(stackd string) string {
	var unique []string
	for _, p := range []string{filepath.Dir(stackd), "/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin"} {
		if !slices.Contains(unique, p) {
			unique = append(unique, p)
		}
	}
	return strings.Join(unique, ":")
}

func xmlEscape(s string) string {
	var b strings.Builder
	xml.EscapeText(&b, []byte(s))
	return b.String()
}

func (a Autostart) sync() error {
	if !a.enabled() {
		return nil
	}
	stackd, err := stackdBinary()
	if err != nil {
		return err
	}
	logs := a.paths.Home + "/logs"
	if err := mkdirs(logs, a.paths.Agents); err != nil {
		return err
	}
	script := a.paths.Home + "/autostart.sh"
	contents := "#!/bin/bash\nexport PATH=" + shellQuote(launchdPath(stackd)) + "\n" +
		shellQuote(stackd) + " 'autostart' 'run'\n"
	if err := os.WriteFile(script, []byte(contents), 0o755); err != nil {
		return err
	}
	plist := strings.NewReplacer(
		"{script}", xmlEscape(script),
		"{path}", xmlEscape(launchdPath(stackd)),
		"{home}", xmlEscape(strings.TrimRight(os.Getenv("HOME"), "/")),
		"{stdout}", xmlEscape(logs+"/autostart.log"),
		"{stderr}", xmlEscape(logs+"/autostart.error.log"),
	).Replace(plistTemplate)
	if exists(a.paths.plist()) {
		a.launchctl("unload", a.paths.plist())
	}
	if err := os.WriteFile(a.paths.plist(), []byte(plist), 0o644); err != nil {
		return err
	}
	a.launchctl("load", a.paths.plist())
	return nil
}

const plistTemplate = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>com.stackd.autostart</string>
    <key>ProgramArguments</key>
    <array>
        <string>/bin/bash</string>
        <string>{script}</string>
    </array>
    <key>EnvironmentVariables</key>
    <dict>
        <key>PATH</key>
        <string>{path}</string>
        <key>HOME</key>
        <string>{home}</string>
    </dict>
    <key>RunAtLoad</key>
    <true/>
    <key>ProcessType</key>
    <string>Background</string>
    <key>LowPriorityIO</key>
    <true/>
    <key>Nice</key>
    <integer>10</integer>
    <key>StandardOutPath</key>
    <string>{stdout}</string>
    <key>StandardErrorPath</key>
    <string>{stderr}</string>
</dict>
</plist>`
