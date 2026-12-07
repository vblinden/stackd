package stackd

import (
	"os"
	"path"
	"strconv"
	"strings"
)

// env is what a service needs from its surroundings.
type env struct {
	paths  Paths
	docker Docker
}

// service is the behaviour specific to one service type.
type service interface {
	displayName() string
	versions() []string
	dockerSpec(Instance) DockerSpec
	provision(Instance) error
	start(Instance) error
	envVariables(Instance) []pair
	credentials(Instance) []pair
	openURL(Instance) string
	details(Instance) []pair
}

// databaseService can manage named databases.
type databaseService interface {
	databaseExists(Instance, string) (bool, error)
	createDatabase(Instance, string) error
}

// base provides the defaults shared by services.
type base struct{ env }

func (base) versions() []string          { return []string{"latest"} }
func (base) provision(Instance) error    { return nil }
func (base) credentials(Instance) []pair { return nil }
func (base) openURL(Instance) string     { return "" }
func (base) details(Instance) []pair     { return nil }

// serviceOrder is the registration order used in listings.
var serviceOrder = []string{"mailpit", "valkey", "mysql", "mariadb", "postgresql", "meilisearch", "minio"}

func newServices(e env) map[string]service {
	b := base{e}
	return map[string]service{
		"mailpit": mailpit{b}, "valkey": valkey{b}, "mysql": mysql{b}, "mariadb": mariadb{b},
		"postgresql": postgres{b}, "meilisearch": meilisearch{b}, "minio": minio{b},
	}
}

func httpURL(port int) string { return "http://" + bindAddress + ":" + strconv.Itoa(port) }

type valkey struct{ base }

func (valkey) displayName() string { return "Valkey" }

func (s valkey) dockerSpec(i Instance) DockerSpec {
	return DockerSpec{Image: "valkey/valkey:8", Ports: []portMap{{i.Port, 6379}}, Volumes: []pair{{s.paths.data(i), "/data"}}}
}

func (s valkey) writeConfig(i Instance) (string, error) {
	file := s.paths.instance(i) + "/valkey.conf"
	config := strings.Join([]string{
		"bind " + bindAddress, "port " + strconv.Itoa(i.Port), "dir " + s.paths.data(i),
		"daemonize no", `save ""`, "appendonly no", "protected-mode yes", "maxmemory 64mb",
		"maxmemory-policy allkeys-lru", "hz 10", "tcp-keepalive 60", "lazyfree-lazy-eviction yes",
	}, "\n")
	return file, os.WriteFile(file, []byte(config), 0o644)
}

func (s valkey) binary() (string, error) {
	return resolveBinary(s.paths, "valkey", "valkey-server", func(target string) error {
		build := dirOf(target) + "/build-" + valkeyVersion
		root, err := installFromTarball(valkeyURL, build, "Valkey source", valkeySHA256)
		if err != nil {
			return err
		}
		if dir := build + "/valkey-" + valkeyVersion; isDir(dir) {
			root = dir
		}
		return compile(root, "valkey-server", target, "Valkey")
	})
}

func (s valkey) provision(i Instance) error {
	if _, err := s.writeConfig(i); err != nil {
		return err
	}
	_, err := s.binary()
	return err
}

func (s valkey) start(i Instance) error {
	binary, err := s.binary()
	if err != nil {
		return err
	}
	config, err := s.writeConfig(i)
	if err != nil {
		return err
	}
	return startProcess([]string{binary, config}, s.paths.pidFile(i), s.paths.outputLog(i))
}

func (valkey) envVariables(i Instance) []pair {
	return []pair{
		{"REDIS_CLIENT", "phpredis"}, {"REDIS_HOST", bindAddress}, {"REDIS_PASSWORD", "null"},
		{"REDIS_PORT", strconv.Itoa(i.Port)}, {"CACHE_STORE", "redis"},
		{"SESSION_DRIVER", "redis"}, {"QUEUE_CONNECTION", "redis"},
	}
}

func (s valkey) details(i Instance) []pair {
	return []pair{{"config", s.paths.instance(i) + "/valkey.conf"}}
}

type mailpit struct{ base }

func (mailpit) displayName() string { return "Mailpit" }

func (s mailpit) dockerSpec(i Instance) DockerSpec {
	return DockerSpec{
		Image:   "axllent/mailpit",
		Ports:   []portMap{{i.Port, 1025}, {i.webPort(), 8025}},
		Volumes: []pair{{s.paths.data(i), "/data"}},
		Command: []string{"--smtp", "0.0.0.0:1025", "--listen", "0.0.0.0:8025", "--database", "/data/mailpit.db", "--max", "500"},
	}
}

// mailpitDownloadURL uses Mailpit's release names (arm64, amd64).
func mailpitDownloadURL() string {
	return strings.Replace(mailpitURL, "{arch}", byArch("arm64", "amd64"), 1)
}

func (s mailpit) binary() (string, error) {
	return resolveBinary(s.paths, "mailpit", "mailpit", func(target string) error {
		url := mailpitDownloadURL()
		archive := dirOf(target) + "/" + path.Base(url)
		if err := download(url, archive, "Mailpit", ""); err != nil {
			return err
		}
		defer os.Remove(archive)
		if err := extractTarGz(archive, dirOf(target), "Mailpit"); err != nil {
			return err
		}
		return os.Chmod(target, 0o755)
	})
}

func (s mailpit) provision(Instance) error { _, err := s.binary(); return err }

func (s mailpit) start(i Instance) error {
	binary, err := s.binary()
	if err != nil {
		return err
	}
	return startProcess([]string{binary,
		"--smtp", bindAddress + ":" + strconv.Itoa(i.Port),
		"--listen", bindAddress + ":" + strconv.Itoa(i.webPort()),
		"--database", s.paths.data(i) + "/mailpit.db",
		"--max", "500",
	}, s.paths.pidFile(i), s.paths.outputLog(i))
}

func (mailpit) envVariables(i Instance) []pair {
	return []pair{
		{"MAIL_MAILER", "smtp"}, {"MAIL_HOST", bindAddress}, {"MAIL_PORT", strconv.Itoa(i.Port)},
		{"MAIL_USERNAME", "null"}, {"MAIL_PASSWORD", "null"}, {"MAIL_ENCRYPTION", "null"},
		{"MAIL_FROM_ADDRESS", "hello@example.com"}, {"MAIL_FROM_NAME", "${APP_NAME}"},
		{"STACKD_MAILPIT_WEB", httpURL(i.webPort())},
	}
}

func (mailpit) openURL(i Instance) string { return httpURL(i.webPort()) }
func (mailpit) details(i Instance) []pair {
	return []pair{{"web_port", strconv.Itoa(i.webPort())}}
}

type meilisearch struct{ base }

func (meilisearch) displayName() string { return "Meilisearch" }

func (s meilisearch) dockerSpec(i Instance) DockerSpec {
	vars := []pair{{"MEILI_ENV", "development"}, {"MEILI_NO_ANALYTICS", "true"}}
	if key := i.str("master_key", ""); key != "" {
		vars = append(vars, pair{"MEILI_MASTER_KEY", key})
	}
	return DockerSpec{Image: "getmeili/meilisearch:v1.51", Ports: []portMap{{i.Port, 7700}}, Env: vars,
		Volumes: []pair{{s.paths.data(i), "/meili_data"}}}
}

func (s meilisearch) binary() (string, error) {
	return resolveBinary(s.paths, "meilisearch", "meilisearch", func(target string) error {
		return downloadExecutable(meilisearchURL(), target, "Meilisearch")
	})
}

func (s meilisearch) provision(Instance) error { _, err := s.binary(); return err }

func (s meilisearch) start(i Instance) error {
	binary, err := s.binary()
	if err != nil {
		return err
	}
	command := []string{binary, "--http-addr", bindAddress + ":" + strconv.Itoa(i.Port),
		"--db-path", s.paths.data(i) + "/data.ms", "--env", "development", "--no-analytics"}
	if key := i.str("master_key", ""); key != "" {
		command = append(command, "--master-key", key)
	}
	return startProcess(command, s.paths.pidFile(i), s.paths.outputLog(i))
}

func (meilisearch) envVariables(i Instance) []pair {
	key := i.str("master_key", "")
	if key == "" {
		key = "null"
	}
	return []pair{{"SCOUT_DRIVER", "meilisearch"}, {"MEILISEARCH_HOST", httpURL(i.Port)}, {"MEILISEARCH_KEY", key}}
}

func (meilisearch) credentials(i Instance) []pair {
	return []pair{{"master key", i.str("master_key", "")}}
}

func (meilisearch) openURL(i Instance) string { return httpURL(i.Port) }

type minio struct{ base }

func (minio) displayName() string { return "MinIO" }

func minioKeys(i Instance) (string, string) {
	return i.str("access_key", "stackd"), i.str("secret_key", "secretkey")
}

func (s minio) dockerSpec(i Instance) DockerSpec {
	user, secret := minioKeys(i)
	return DockerSpec{
		Image:   "minio/minio",
		Ports:   []portMap{{i.Port, 9000}, {i.consolePort(), 9001}},
		Env:     []pair{{"MINIO_ROOT_USER", user}, {"MINIO_ROOT_PASSWORD", secret}},
		Volumes: []pair{{s.paths.data(i), "/data"}},
		Command: []string{"server", "/data", "--address", "0.0.0.0:9000", "--console-address", "0.0.0.0:9001"},
	}
}

func (s minio) binary() (string, error) {
	return resolveBinary(s.paths, "minio", "minio", func(target string) error {
		return downloadExecutable(minioURL(), target, "MinIO")
	})
}

func (s minio) provision(Instance) error { _, err := s.binary(); return err }

func (s minio) start(i Instance) error {
	binary, err := s.binary()
	if err != nil {
		return err
	}
	user, secret := minioKeys(i)
	return startProcess([]string{binary, "server", s.paths.data(i),
		"--address", bindAddress + ":" + strconv.Itoa(i.Port),
		"--console-address", bindAddress + ":" + strconv.Itoa(i.consolePort()),
	}, s.paths.pidFile(i), s.paths.outputLog(i),
		"MINIO_ROOT_USER="+user, "MINIO_ROOT_PASSWORD="+secret, "MINIO_API_REQUESTS_MAX=32")
}

func (minio) envVariables(i Instance) []pair {
	user, secret := minioKeys(i)
	return []pair{
		{"FILESYSTEM_DISK", "s3"}, {"AWS_ACCESS_KEY_ID", user}, {"AWS_SECRET_ACCESS_KEY", secret},
		{"AWS_DEFAULT_REGION", "us-east-1"}, {"AWS_BUCKET", i.str("bucket", "laravel")},
		{"AWS_ENDPOINT", httpURL(i.Port)}, {"AWS_USE_PATH_STYLE_ENDPOINT", "true"},
		{"STACKD_MINIO_CONSOLE", httpURL(i.consolePort())},
	}
}

func (minio) credentials(i Instance) []pair {
	user, secret := minioKeys(i)
	return []pair{{"username", user}, {"password", secret}}
}

func (minio) openURL(i Instance) string { return httpURL(i.consolePort()) }
func (minio) details(i Instance) []pair {
	return []pair{{"console_port", strconv.Itoa(i.consolePort())}}
}
