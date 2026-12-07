package stackd

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

func openTarget(target string) error {
	if !quickRun("open", target).ok() {
		return fmt.Errorf("Failed to open URL: %s", target)
	}
	return nil
}

func connectionURL(driver string, port int, user, password, name string) (string, error) {
	auth := ""
	var scheme string
	switch driver {
	case "mysql", "mariadb":
		scheme = "mysql"
	case "postgresql":
		scheme = "postgresql"
	case "redis", "valkey":
		scheme = "redis"
	default:
		return "", errors.New("Unsupported database driver: " + driver)
	}
	if scheme == "redis" {
		if password != "" {
			auth = ":" + rawURLEncode(password) + "@"
		}
	} else {
		auth = rawURLEncode(user)
		if password != "" {
			auth += ":" + rawURLEncode(password)
		}
		auth += "@"
	}
	return scheme + "://" + auth + bindAddress + ":" + strconv.Itoa(port) +
		"?env=local&name=" + url.QueryEscape(name), nil
}

const tablePlusApp = "/Applications/TablePlus.app"

func openDatabase(i Instance) error {
	driver, user := i.Service, ""
	switch i.Service {
	case "mysql", "mariadb":
		user = i.str("username", "root")
	case "postgresql":
		user = i.str("username", "laravel")
	case "valkey":
		driver = "redis"
	}
	target, err := connectionURL(driver, i.Port, user, i.str("password", ""), "stackd "+i.ID())
	if err != nil {
		return err
	}
	if (isDir(tablePlusApp) || which("tableplus") != "") &&
		(openTarget(target) == nil || quickRun("open", "-a", "TablePlus", target).ok()) {
		return nil
	}
	return errors.New("TablePlus is not installed. Install it from https://tableplus.com or open manually.")
}

// conflicts are the Homebrew formulas that compete with each service.
var conflicts = map[string][]string{
	"mysql": {"mysql"}, "mariadb": {"mariadb"}, "postgresql": {"postgresql"},
	"valkey": {"valkey", "redis"}, "mailpit": {"mailpit"}, "meilisearch": {"meilisearch"}, "minio": {"minio"},
}

// filterConflicts matches installed formulas; an empty service means all.
func filterConflicts(installed []string, service string) []string {
	var prefixes, matches []string
	for name, list := range conflicts {
		if service == "" || service == name {
			prefixes = append(prefixes, list...)
		}
	}
	for _, formula := range installed {
		name, _, _ := strings.Cut(formula, "@")
		if slices.Contains(prefixes, name) {
			matches = append(matches, formula)
		}
	}
	slices.Sort(matches)
	return slices.Compact(matches)
}

func installedConflicts(service string) []string {
	brew := findBrew()
	if brew == "" {
		return nil
	}
	r := run(30*time.Second, brew, "list", "--formula")
	if !r.ok() {
		return nil
	}
	return filterConflicts(strings.Fields(r.stdout), service)
}

func uninstallFormulas(formulas []string) error {
	brew := findBrew()
	if brew == "" {
		return errors.New("Homebrew was not found.")
	}
	for _, formula := range formulas {
		run(time.Minute, brew, "services", "stop", formula)
		if r := run(5*time.Minute, brew, "uninstall", "--force", formula); !r.ok() {
			return r.message("Failed to uninstall Homebrew formula [" + formula + "].")
		}
	}
	return nil
}

type status string

const (
	pass status = "pass"
	warn status = "warn"
	fail status = "fail"
)

type check struct {
	group, label string
	status       status
	message      string
}

func pick(ok bool, yes, no status) status {
	if ok {
		return yes
	}
	return no
}

func either(ok bool, yes, no string) string {
	if ok {
		return yes
	}
	return no
}

var phpScript = regexp.MustCompile(`(?m)^'[^']*/php[0-9.]*' `)

var bareStackd = regexp.MustCompile(`'stackd'|(?m)^\s*stackd\s`)

// doctor diagnoses the environment, dependencies and instances.
func doctor(m Manager) ([]check, error) {
	var checks []check
	add := func(group, label string, s status, message string) {
		checks = append(checks, check{group, label, s, message})
	}

	mac := runtime.GOOS == "darwin"
	add("Environment", "Operating system", pick(mac, pass, fail),
		either(mac, "macOS", runtime.GOOS+" (stackd currently targets macOS)"))

	for _, tool := range []struct {
		name, purpose string
		missing       status
	}{
		{"tar", "extract downloaded archives", fail},
		{"make", "compile Valkey / MariaDB from source", warn},
		{"cmake", "build MariaDB from source", warn},
	} {
		path := which(tool.name)
		add("Tooling", tool.name, pick(path != "", pass, tool.missing),
			either(path != "", path, "Missing — needed to "+tool.purpose))
	}

	if findBrew() == "" {
		add("Homebrew", "brew", warn, "Not found — optional, used to install build tools and detect conflicts")
	} else if found := installedConflicts(""); len(found) == 0 {
		add("Homebrew", "Conflicting packages", pass, "None of mysql/mariadb/postgresql/redis/valkey/…")
	} else {
		add("Homebrew", "Conflicting packages", warn,
			strings.Join(found, ", ")+" — may fight stackd for ports; uninstall or use stackd create")
	}

	writable := m.paths.ensureHome() == nil
	add("Storage", "stackd home", pick(writable, pass, fail), either(writable, m.paths.Home, "Unable to write to "+m.paths.Home))
	agents := isDir(m.paths.Agents)
	add("Storage", "LaunchAgents directory", pick(agents, pass, warn),
		either(agents, m.paths.Agents, m.paths.Agents+" missing — autostart may fail"))

	script := m.paths.Home + "/autostart.sh"
	contents, scriptErr := os.ReadFile(script)
	switch {
	case !m.autostart.enabled():
		add("Autostart", "Start at login", pass, "Not configured")
	case scriptErr != nil:
		add("Autostart", "LaunchAgent script", fail, "autostart.sh is missing — run stackd autostart enable")
	case bareStackd.Match(contents):
		add("Autostart", "LaunchAgent script", fail, "autostart.sh calls bare `stackd`, which launchd cannot find — run stackd autostart enable")
	case phpScript.Match(contents):
		add("Autostart", "LaunchAgent script", fail, "autostart.sh still runs the PHP version — run stackd autostart enable")
	case !isFile(m.paths.plist()):
		add("Autostart", "LaunchAgent plist", fail, "com.stackd.autostart.plist is missing — run stackd autostart enable")
	default:
		add("Autostart", "LaunchAgent script", pass, script)
	}

	instances, err := m.repo.All()
	if err != nil {
		return nil, err
	}
	configured, err := m.settings.Runtime()
	if err != nil {
		return nil, err
	}
	if configured == runtimeDocker || slices.ContainsFunc(instances, Instance.isDocker) {
		if bin, err := m.docker.binary(); err != nil {
			add("Docker", "docker CLI", fail, "Not found — install Docker Desktop or run stackd runtime native")
		} else {
			running := m.docker.daemonRunning()
			add("Docker", "docker CLI", pass, bin)
			add("Docker", "Docker daemon", pick(running, pass, fail),
				either(running, "Reachable", "Not running — open Docker Desktop and try again"))
		}
	}

	latest := mysqlDownloads[mysqlLatest]
	for _, endpoint := range []struct{ label, url string }{
		{"MySQL downloads", byArch(latest.arm64, latest.x86)},
		{"MariaDB source", mariadbURL},
		{"PostgreSQL binaries", postgresURL()},
		{"Valkey source", valkeyURL},
		{"Mailpit releases", mailpitDownloadURL()},
		{"Meilisearch releases", meilisearchURL()},
		{"MinIO downloads", minioURL()},
		{"GitHub API", "https://api.github.com"},
	} {
		ok, message := probe(endpoint.url)
		add("Endpoints", endpoint.label, pick(ok, pass, fail), message)
	}

	if len(instances) == 0 {
		add("Instances", "Registered instances", warn, "None yet — run stackd create")
	}
	for _, i := range instances {
		address := bindAddress + ":" + strconv.Itoa(i.Port)
		if !m.isRunning(i) {
			add("Instances", i.ID(), warn, "Stopped · "+address)
			continue
		}
		open := portOpen(i.Port, time.Second)
		add("Instances", i.ID(), pick(open, pass, fail),
			either(open, "Running · "+address, "Process running but "+address+" is not accepting connections"))
	}

	tablePlus := isDir(tablePlusApp)
	add("Optional", "TablePlus", pick(tablePlus, pass, warn), either(tablePlus,
		"Installed — stackd open mysql supported", "Not installed — install from https://tableplus.com for database opening"))
	add("Optional", "Registered services", pass, strings.Join(serviceOrder, ", "))
	return checks, nil
}

// probe checks a download URL with a HEAD request.
var probe = func(target string) (bool, string) {
	client := *httpClient
	client.Timeout = 10 * time.Second
	res, err := client.Head(target)
	if err != nil {
		return false, err.Error()
	}
	res.Body.Close()
	if res.StatusCode >= 400 {
		return false, fmt.Sprintf("Unreachable (%d)", res.StatusCode)
	}
	return true, fmt.Sprintf("Reachable (%d)", res.StatusCode)
}
