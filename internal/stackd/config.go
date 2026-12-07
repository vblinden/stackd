package stackd

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const bindAddress = "127.0.0.1"

const (
	runtimeNative = "native"
	runtimeDocker = "docker"
)

var serviceTypes = []string{"mysql", "mariadb", "postgresql", "valkey", "mailpit", "meilisearch", "minio"}

var defaultPorts = map[string]int{
	"mysql": 3306, "mariadb": 3307, "postgresql": 5432, "valkey": 6379,
	"mailpit": 1025, "meilisearch": 7700, "minio": 9000,
}

type mysqlDownload struct{ release, arm64, x86 string }

var mysqlDownloads = map[string]mysqlDownload{
	"8.4": {"8.4.11",
		"https://cdn.mysql.com/Downloads/MySQL-8.4/mysql-8.4.11-macos15-arm64.tar.gz",
		"https://cdn.mysql.com/Downloads/MySQL-8.4/mysql-8.4.11-macos15-x86_64.tar.gz"},
	"8.0": {"8.0.44",
		"https://cdn.mysql.com/Downloads/MySQL-8.0/mysql-8.0.44-macos15-arm64.tar.gz",
		"https://cdn.mysql.com/Downloads/MySQL-8.0/mysql-8.0.44-macos15-x86_64.tar.gz"},
}

const (
	mysqlLatest = "8.4"

	mariadbVersion = "11.4.12"
	mariadbURL     = "https://archive.mariadb.org/mariadb-11.4.12/source/mariadb-11.4.12.tar.gz"

	postgresVersion = "18.4.0"

	valkeyVersion = "9.1.1"
	valkeyURL     = "https://github.com/valkey-io/valkey/archive/refs/tags/9.1.1.tar.gz"
	valkeySHA256  = "7d7232acd1b8a49b4e05d07a00b3ca8c801ae06ab633ca6a3423bc5f385ab7ee"

	mailpitURL = "https://github.com/axllent/mailpit/releases/latest/download/mailpit-darwin-{arch}.tar.gz"
)

// machineArch is the macOS name of the CPU architecture.
func machineArch() string {
	if runtime.GOARCH == "arm64" {
		return "arm64"
	}
	return "x86_64"
}

func darwinTriple() string {
	if machineArch() == "arm64" {
		return "aarch64-apple-darwin"
	}
	return "x86_64-apple-darwin"
}

func byArch(arm64, x86 string) string {
	if machineArch() == "arm64" {
		return arm64
	}
	return x86
}

func postgresURL() string {
	return "https://github.com/theseus-rs/postgresql-binaries/releases/download/" + postgresVersion +
		"/postgresql-" + postgresVersion + "-" + darwinTriple() + ".tar.gz"
}

func meilisearchURL() string {
	base := "https://github.com/meilisearch/meilisearch/releases/download/v1.51.0/"
	return base + byArch("meilisearch-macos-apple-silicon", "meilisearch-macos-amd64")
}

func minioURL() string {
	return "https://dl.min.io/server/minio/release/" + byArch("darwin-arm64", "darwin-amd64") + "/minio"
}

// Paths locates everything stackd stores on disk.
type Paths struct {
	Home   string
	Agents string
}

func defaultPaths() Paths {
	user := strings.TrimRight(os.Getenv("HOME"), "/")
	home := os.Getenv("STACKD_HOME")
	if home == "" {
		home = user + "/.stackd"
	}
	return Paths{Home: home, Agents: user + "/Library/LaunchAgents"}
}

func (p Paths) instances() string  { return p.Home + "/instances" }
func (p Paths) binaries() string   { return p.Home + "/binaries" }
func (p Paths) registry() string   { return p.Home + "/registry.json" }
func (p Paths) autostart() string  { return p.Home + "/autostart.json" }
func (p Paths) configFile() string { return p.Home + "/config.json" }
func (p Paths) plist() string      { return p.Agents + "/com.stackd.autostart.plist" }

func (p Paths) instance(i Instance) string { return p.instances() + "/" + i.Service + "/" + i.Name }
func (p Paths) data(i Instance) string     { return p.instance(i) + "/data" }
func (p Paths) logs(i Instance) string     { return p.instance(i) + "/logs" }
func (p Paths) pidFile(i Instance) string  { return p.instance(i) + "/process.pid" }
func (p Paths) outputLog(i Instance) string {
	return p.logs(i) + "/output.log"
}

func (p Paths) binary(parts ...string) string {
	return filepath.Join(append([]string{p.binaries()}, parts...)...)
}

func (p Paths) ensureHome() error {
	return mkdirs(p.Home, p.instances(), p.binaries())
}

func mkdirs(dirs ...string) error {
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return nil
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func isExecutable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0
}
