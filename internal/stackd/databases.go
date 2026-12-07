package stackd

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

var databaseName = regexp.MustCompile(`^[A-Za-z0-9_]+$`)

func assertDatabaseName(name string) error {
	if !databaseName.MatchString(name) {
		return fmt.Errorf("Invalid database name [%s].", name)
	}
	return nil
}

func dbVariables(i Instance, connection, user string) []pair {
	return []pair{
		{"DB_CONNECTION", connection}, {"DB_HOST", bindAddress}, {"DB_PORT", strconv.Itoa(i.Port)},
		{"DB_DATABASE", i.str("database", "laravel")}, {"DB_USERNAME", i.str("username", user)},
		{"DB_PASSWORD", i.str("password", "")},
	}
}

func dbCredentials(i Instance, user string) []pair {
	return []pair{{"username", i.str("username", user)}, {"password", i.str("password", "")}}
}

func (e env) dockerExec(i Instance, command ...string) ([]string, error) {
	bin, err := e.docker.binary()
	return append([]string{bin, "exec", e.docker.name(i)}, command...), err
}

func (e env) bootstrapped(i Instance) string { return e.paths.instance(i) + "/.bootstrapped" }

func markBootstrapped(file string) error { return os.WriteFile(file, []byte(now()), 0o644) }

var sqlEscaper = strings.NewReplacer(`\`, `\\`, `'`, `\'`, `"`, `\"`, "\x00", `\0`)

// mysqlFamily is the client behaviour shared by MySQL and MariaDB.
type mysqlFamily struct {
	base
	label        string
	dockerClient string
	nativeClient func(Instance) (string, error)
}

func (f mysqlFamily) socket(i Instance) string { return f.paths.instance(i) + "/mysql.sock" }

func (f mysqlFamily) clientCommand(i Instance, args ...string) ([]string, error) {
	if i.isDocker() {
		command, err := f.dockerExec(i, f.dockerClient, "-uroot")
		return append(command, args...), err
	}
	client, err := f.nativeClient(i)
	return append([]string{client, "-S", f.socket(i), "-u", "root"}, args...), err
}

func (f mysqlFamily) query(i Instance, args ...string) (string, error) {
	command, err := f.clientCommand(i, args...)
	if err != nil {
		return "", err
	}
	r := quickRun(command...)
	if !r.ok() {
		return "", r.message(f.label + " query failed.")
	}
	return r.stdout, nil
}

func (f mysqlFamily) bootstrap(i Instance, timeout time.Duration) error {
	if exists(f.bootstrapped(i)) {
		return nil
	}
	ready := false
	for deadline := time.Now().Add(timeout); !ready && time.Now().Before(deadline); {
		if exists(f.socket(i)) {
			_, err := f.query(i, "-e", "SELECT 1")
			ready = err == nil
		}
		if !ready {
			time.Sleep(200 * time.Millisecond)
		}
	}
	if !ready {
		return errors.New(f.label + " failed to become ready for bootstrapping.")
	}
	user := sqlEscaper.Replace(i.str("username", "root"))
	database := i.str("database", "laravel")
	if err := assertDatabaseName(database); err != nil {
		return err
	}
	for _, statement := range []string{
		fmt.Sprintf("CREATE USER IF NOT EXISTS '%s'@'127.0.0.1' IDENTIFIED BY '%s'", user, sqlEscaper.Replace(i.str("password", ""))),
		fmt.Sprintf("GRANT ALL PRIVILEGES ON *.* TO '%s'@'127.0.0.1' WITH GRANT OPTION", user),
		fmt.Sprintf("CREATE DATABASE IF NOT EXISTS `%s`", database),
		"FLUSH PRIVILEGES",
	} {
		if _, err := f.query(i, "-e", statement); err != nil {
			return err
		}
	}
	return markBootstrapped(f.bootstrapped(i))
}

func (f mysqlFamily) databaseExists(i Instance, name string) (bool, error) {
	if err := assertDatabaseName(name); err != nil {
		return false, err
	}
	out, err := f.query(i, "-N", "-B", "-e",
		fmt.Sprintf("SELECT SCHEMA_NAME FROM INFORMATION_SCHEMA.SCHEMATA WHERE SCHEMA_NAME = '%s'", name))
	return strings.TrimSpace(out) != "", err
}

func (f mysqlFamily) createDatabase(i Instance, name string) error {
	if err := assertDatabaseName(name); err != nil {
		return err
	}
	_, err := f.query(i, "-e", fmt.Sprintf("CREATE DATABASE IF NOT EXISTS `%s`", name))
	return err
}

func (f mysqlFamily) config(i Instance, basedir string, extra ...string) error {
	lines := []string{
		"[mysqld]", "bind-address = " + bindAddress, "port = " + strconv.Itoa(i.Port),
		"datadir = " + f.paths.data(i), "socket = " + f.socket(i),
		"pid-file = " + f.paths.instance(i) + "/mysqld.pid",
		"log-error = " + f.paths.logs(i) + "/error.log", "character-set-server = utf8mb4",
		"collation-server = utf8mb4_unicode_ci", "skip-name-resolve", "skip-log-bin",
		"performance_schema = OFF", "innodb_buffer_pool_size = 64M", "innodb_log_buffer_size = 2M",
		"innodb_flush_log_at_trx_commit = 2", "key_buffer_size = 16K",
		"table_open_cache = 200", "table_definition_cache = 400", "thread_cache_size = 8",
		"tmp_table_size = 8M", "max_heap_table_size = 8M",
		"max_connections = 50", "basedir = " + basedir,
	}
	lines = append(lines, extra...)
	return os.WriteFile(f.paths.instance(i)+"/my.cnf", []byte(strings.Join(lines, "\n")), 0o644)
}

type mysql struct{ base }

func (mysql) displayName() string { return "MySQL" }
func (mysql) versions() []string  { return []string{"8.4", "8.0", "latest"} }

func mysqlVersion(i Instance) string {
	if i.Version == "" || i.Version == "latest" {
		return mysqlLatest
	}
	return i.Version
}

func (s mysql) family() mysqlFamily {
	return mysqlFamily{s.base, "MySQL", "mysql", func(i Instance) (string, error) {
		dir, err := s.basedir(i)
		if err == nil && !isExecutable(dir+"/bin/mysql") {
			err = errors.New("MySQL client binary was not found.")
		}
		return dir + "/bin/mysql", err
	}}
}

func (s mysql) basedir(i Instance) (string, error) {
	version := mysqlVersion(i)
	d, ok := mysqlDownloads[version]
	if !ok {
		return "", fmt.Errorf("Unsupported MySQL version [%s].", version)
	}
	return s.paths.binary("mysql", version, "mysql-"+d.release+"-macos15-"+machineArch()), nil
}

func (s mysql) dockerSpec(i Instance) DockerSpec {
	return DockerSpec{
		Image:   "mysql:" + mysqlVersion(i),
		Ports:   []portMap{{i.Port, 3306}},
		Env:     []pair{{"MYSQL_ALLOW_EMPTY_PASSWORD", "yes"}, {"MYSQL_DATABASE", i.str("database", "laravel")}},
		Volumes: []pair{{s.paths.data(i), "/var/lib/mysql"}},
	}
}

func (s mysql) install(i Instance) (string, error) {
	dir, err := s.basedir(i)
	if err != nil || isExecutable(dir+"/bin/mysqld") {
		return dir, err
	}
	d := mysqlDownloads[mysqlVersion(i)]
	if _, err := installFromTarball(byArch(d.arm64, d.x86), s.paths.binary("mysql", mysqlVersion(i)), "MySQL", ""); err != nil {
		return "", err
	}
	if !isExecutable(dir + "/bin/mysqld") {
		return "", errors.New("MySQL download completed but mysqld was not found.")
	}
	return dir, nil
}

func (s mysql) writeConfig(i Instance, dir string) error {
	return s.family().config(i, dir, "sql_mode = STRICT_TRANS_TABLES,NO_ENGINE_SUBSTITUTION")
}

func (s mysql) provision(i Instance) error {
	dir, err := s.install(i)
	if err != nil {
		return err
	}
	if !exists(s.paths.data(i) + "/mysql") {
		err := runOrFail(defaultTimeout, dir+"/bin/mysqld", "--initialize-insecure",
			"--datadir="+s.paths.data(i), "--basedir="+dir)
		if err != nil {
			return err
		}
	}
	return s.writeConfig(i, dir)
}

func (s mysql) start(i Instance) error {
	dir, err := s.install(i)
	if err != nil {
		return err
	}
	if err := s.writeConfig(i, dir); err != nil {
		return err
	}
	command := []string{dir + "/bin/mysqld", "--defaults-file=" + s.paths.instance(i) + "/my.cnf"}
	if err := startProcess(command, s.paths.pidFile(i), s.paths.outputLog(i)); err != nil {
		return err
	}
	return s.family().bootstrap(i, 30*time.Second)
}

func (mysql) envVariables(i Instance) []pair { return dbVariables(i, "mysql", "root") }
func (mysql) credentials(i Instance) []pair  { return dbCredentials(i, "root") }

func (s mysql) details(i Instance) []pair {
	d := []pair{{"database", i.str("database", "laravel")}, {"version", mysqlVersion(i)}}
	if !i.isDocker() {
		d = append(d, pair{"socket", s.family().socket(i)})
	}
	return d
}

func (s mysql) databaseExists(i Instance, n string) (bool, error) {
	return s.family().databaseExists(i, n)
}
func (s mysql) createDatabase(i Instance, n string) error { return s.family().createDatabase(i, n) }

type mariadb struct{ base }

func (mariadb) displayName() string { return "MariaDB" }
func (mariadb) versions() []string  { return []string{"11.4", "latest"} }

func (s mariadb) prefix() string { return s.paths.binary("mariadb", mariadbVersion, "prefix") }

func (s mariadb) server() string {
	for _, p := range []string{"/bin/mariadbd", "/sbin/mariadbd", "/bin/mysqld"} {
		if isExecutable(s.prefix() + p) {
			return s.prefix() + p
		}
	}
	return s.prefix() + "/bin/mariadbd"
}

func (s mariadb) family() mysqlFamily {
	return mysqlFamily{s.base, "MariaDB", "mariadb", func(Instance) (string, error) {
		for _, p := range []string{"/bin/mariadb", "/bin/mysql"} {
			if isExecutable(s.prefix() + p) {
				return s.prefix() + p, nil
			}
		}
		return "", errors.New("MariaDB client binary was not found.")
	}}
}

func versionOr(i Instance, fallback string) string {
	if i.Version == "" || i.Version == "latest" {
		return fallback
	}
	return i.Version
}

func (s mariadb) dockerSpec(i Instance) DockerSpec {
	return DockerSpec{
		Image:   "mariadb:" + versionOr(i, "11.4"),
		Ports:   []portMap{{i.Port, 3306}},
		Env:     []pair{{"MARIADB_ALLOW_EMPTY_ROOT_PASSWORD", "1"}, {"MARIADB_DATABASE", i.str("database", "laravel")}},
		Volumes: []pair{{s.paths.data(i), "/var/lib/mysql"}},
	}
}

func findBrew() string {
	for _, p := range []string{"/opt/homebrew/bin/brew", "/usr/local/bin/brew", which("brew")} {
		if p != "" && isExecutable(p) {
			return p
		}
	}
	return ""
}

// brewInstall asks before installing a missing build dependency.
func brewInstall(formula, why string) error {
	brew := findBrew()
	if brew == "" || !isTTY(os.Stdin) || !isTTY(os.Stdout) ||
		!ask(os.Stdin, os.Stdout, why+" Install "+formula+" with Homebrew?", true) {
		return errors.New(why + " Install it with Homebrew: brew install " + formula)
	}
	return step("Installing "+formula+" with Homebrew...", func() error {
		return runOrFail(10*time.Minute, brew, "install", formula)
	})
}

func openSSLPrefix() string {
	var candidates []string
	if brew := findBrew(); brew != "" {
		for _, formula := range []string{"openssl@3", "openssl"} {
			candidates = append(candidates, strings.TrimSpace(quickRun(brew, "--prefix", formula).stdout))
		}
	}
	candidates = append(candidates, "/opt/homebrew/opt/openssl@3", "/usr/local/opt/openssl@3",
		"/opt/homebrew/opt/openssl", "/usr/local/opt/openssl")
	for _, c := range candidates {
		if c != "" && isFile(c+"/include/openssl/ssl.h") {
			return c
		}
	}
	return ""
}

// install builds MariaDB from source; there are no official macOS binaries.
func (s mariadb) install() error {
	if isExecutable(s.server()) {
		return nil
	}
	root := s.paths.binary("mariadb", mariadbVersion)
	source := root + "/mariadb-" + mariadbVersion
	if !isDir(source) {
		if _, err := installFromTarball(mariadbURL, root, "MariaDB source", ""); err != nil {
			return err
		}
	}
	if !isDir(source) {
		return errors.New("MariaDB source directory was not found after download.")
	}
	if which("cmake") == "" {
		if err := brewInstall("cmake", "cmake is required to build MariaDB."); err != nil {
			return err
		}
	}
	cmake := which("cmake")
	if cmake == "" {
		return errors.New("cmake could not be found on PATH. Try opening a new terminal, then re-run this command.")
	}
	if openSSLPrefix() == "" {
		if err := brewInstall("openssl@3", "OpenSSL is required to build MariaDB."); err != nil {
			return err
		}
	}
	ssl := openSSLPrefix()
	if ssl == "" {
		return errors.New("openssl@3 was installed with Homebrew but could not be located.")
	}

	build, log := root+"/build", root+"/build.log"
	if err := os.RemoveAll(build); err != nil {
		return err
	}
	if err := mkdirs(build, s.prefix()); err != nil {
		return err
	}
	configure := []string{cmake, "-S", source, "-B", build,
		"-DCMAKE_BUILD_TYPE=Release", "-DCMAKE_INSTALL_PREFIX=" + s.prefix(), "-DWITH_SSL=bundled",
		// Bundled wolfSSL makes Connector/C default to GnuTLS; force OpenSSL instead.
		"-DCONC_WITH_SSL=OPENSSL", "-DOPENSSL_ROOT_DIR=" + ssl,
		// System zlib's SDK include path breaks libc++ header resolution on modern macOS.
		"-DWITH_ZLIB=bundled", "-DWITH_UNIT_TESTS=OFF", "-DWITH_WSREP=OFF",
		"-DPLUGIN_COLUMNSTORE=NO", "-DPLUGIN_MROONGA=NO", "-DPLUGIN_ROCKSDB=NO",
		"-DPLUGIN_SPIDER=NO", "-DPLUGIN_TOKUDB=NO", "-DPLUGIN_CONNECT=NO",
	}
	if sdk := strings.TrimSpace(quickRun("xcrun", "--show-sdk-path").stdout); sdk != "" && isDir(sdk) {
		configure = append(configure, "-DCMAKE_OSX_SYSROOT="+sdk)
	}
	for _, stage := range []struct {
		label   string
		timeout time.Duration
		command []string
	}{
		{"Configuring", 10 * time.Minute, configure},
		{"Compiling", time.Hour, []string{cmake, "--build", build, "--parallel", strconv.Itoa(runtime.NumCPU())}},
		{"Installing", 5 * time.Minute, []string{cmake, "--install", build}},
	} {
		err := step(stage.label+" MariaDB...", func() error { return runLogged(stage.timeout, log, stage.command...) })
		if err != nil {
			return err
		}
	}
	if !isExecutable(s.server()) {
		return errors.New("MariaDB build completed but mariadbd was not found.")
	}
	return nil
}

func (s mariadb) writeConfig(i Instance) error {
	return s.family().config(i, s.prefix(), "aria_pagecache_buffer_size = 8M")
}

func (s mariadb) provision(i Instance) error {
	if err := s.install(); err != nil {
		return err
	}
	if !exists(s.paths.data(i) + "/mysql") {
		installDB := s.prefix() + "/scripts/mariadb-install-db"
		if !isExecutable(installDB) {
			installDB = s.prefix() + "/bin/mariadb-install-db"
		}
		if !isExecutable(installDB) {
			return errors.New("mariadb-install-db was not found after building MariaDB.")
		}
		err := step("Provisioning MariaDB...", func() error {
			return runOrFail(2*time.Minute, installDB, "--datadir="+s.paths.data(i),
				"--basedir="+s.prefix(), "--auth-root-authentication-method=normal")
		})
		if err != nil {
			return err
		}
	}
	return s.writeConfig(i)
}

func (s mariadb) start(i Instance) error {
	if err := s.install(); err != nil {
		return err
	}
	if err := s.writeConfig(i); err != nil {
		return err
	}
	command := []string{s.server(), "--defaults-file=" + s.paths.instance(i) + "/my.cnf"}
	if err := startProcess(command, s.paths.pidFile(i), s.paths.outputLog(i)); err != nil {
		return err
	}
	return s.family().bootstrap(i, 45*time.Second)
}

func (mariadb) envVariables(i Instance) []pair { return dbVariables(i, "mariadb", "root") }
func (mariadb) credentials(i Instance) []pair  { return dbCredentials(i, "root") }
func (s mariadb) databaseExists(i Instance, n string) (bool, error) {
	return s.family().databaseExists(i, n)
}
func (s mariadb) createDatabase(i Instance, n string) error { return s.family().createDatabase(i, n) }

type postgres struct{ base }

func (postgres) displayName() string { return "PostgreSQL" }
func (postgres) versions() []string  { return []string{"18", "latest"} }

func (s postgres) dockerSpec(i Instance) DockerSpec {
	tag := versionOr(i, "18")
	// Postgres 18+ keeps data under /var/lib/postgresql/<major>/docker.
	mount := "/var/lib/postgresql/data"
	if major, _ := strconv.Atoi(strings.SplitN(tag, ".", 2)[0]); major >= 18 {
		mount = "/var/lib/postgresql"
	}
	return DockerSpec{
		Image: "postgres:" + tag,
		Ports: []portMap{{i.Port, 5432}},
		Env: []pair{
			{"POSTGRES_USER", i.str("username", "laravel")}, {"POSTGRES_PASSWORD", i.str("password", "")},
			{"POSTGRES_DB", i.str("database", "laravel")}, {"POSTGRES_HOST_AUTH_METHOD", "trust"},
		},
		Volumes: []pair{{s.paths.data(i), mount}},
	}
}

func (s postgres) bin(name string) string {
	return s.paths.binary("postgresql", "postgresql-"+postgresVersion+"-"+darwinTriple(), "bin", name)
}

func (s postgres) install() error {
	if isExecutable(s.bin("postgres")) {
		return nil
	}
	if _, err := installFromTarball(postgresURL(), s.paths.binary("postgresql"), "PostgreSQL", ""); err != nil {
		return err
	}
	if !isExecutable(s.bin("postgres")) {
		return errors.New("PostgreSQL download completed but postgres was not found.")
	}
	return nil
}

func (s postgres) provision(i Instance) error {
	if err := s.install(); err != nil {
		return err
	}
	if exists(s.paths.data(i) + "/PG_VERSION") {
		return nil
	}
	return runOrFail(defaultTimeout, s.bin("initdb"), "-D", s.paths.data(i),
		"--username="+i.str("username", "laravel"), "--auth-local=trust", "--auth-host=trust",
		"--encoding=UTF8", "--locale=C")
}

func (s postgres) start(i Instance) error {
	if err := s.install(); err != nil {
		return err
	}
	command := []string{s.bin("postgres"), "-D", s.paths.data(i), "-h", bindAddress, "-p", strconv.Itoa(i.Port)}
	for _, setting := range []string{
		"shared_buffers=128MB", "work_mem=4MB", "maintenance_work_mem=64MB", "max_connections=40",
		"wal_level=minimal", "max_wal_senders=0", "synchronous_commit=off", "checkpoint_timeout=30min",
		"autovacuum_max_workers=1",
	} {
		command = append(command, "-c", setting)
	}
	if err := startProcess(command, s.paths.pidFile(i), s.paths.outputLog(i)); err != nil {
		return err
	}
	return s.bootstrap(i)
}

func (s postgres) bootstrap(i Instance) error {
	if exists(s.bootstrapped(i)) {
		return nil
	}
	ready := false
	for deadline := time.Now().Add(30 * time.Second); !ready && time.Now().Before(deadline); {
		if ready = quickRun(s.bin("pg_isready"), "-h", bindAddress, "-p", strconv.Itoa(i.Port)).ok(); !ready {
			time.Sleep(200 * time.Millisecond)
		}
	}
	if !ready {
		return errors.New("PostgreSQL failed to become ready for bootstrapping.")
	}
	if err := s.createDatabase(i, i.str("database", "laravel")); err != nil {
		return err
	}
	return markBootstrapped(s.bootstrapped(i))
}

func (s postgres) psql(i Instance, args ...string) ([]string, error) {
	user := i.str("username", "laravel")
	if i.isDocker() {
		command, err := s.dockerExec(i, "psql", "-U", user, "-d", "postgres")
		return append(command, args...), err
	}
	return append([]string{s.bin("psql"), "-h", bindAddress, "-p", strconv.Itoa(i.Port), "-U", user, "-d", "postgres"}, args...), nil
}

func (s postgres) databaseExists(i Instance, name string) (bool, error) {
	if err := assertDatabaseName(name); err != nil {
		return false, err
	}
	command, err := s.psql(i, "-tAc", fmt.Sprintf("SELECT 1 FROM pg_database WHERE datname = '%s'", name))
	if err != nil {
		return false, err
	}
	r := quickRun(command...)
	if !r.ok() {
		return false, r.message("PostgreSQL query failed.")
	}
	return strings.TrimSpace(r.stdout) == "1", nil
}

func (s postgres) createDatabase(i Instance, name string) error {
	if err := assertDatabaseName(name); err != nil {
		return err
	}
	user := i.str("username", "laravel")
	command := []string{s.bin("createdb"), "-h", bindAddress, "-p", strconv.Itoa(i.Port), "-U", user, name}
	if i.isDocker() {
		var err error
		if command, err = s.dockerExec(i, "createdb", "-U", user, name); err != nil {
			return err
		}
	}
	if r := quickRun(command...); !r.ok() && !strings.Contains(r.stderr, "already exists") {
		return r.message("Failed to create database.")
	}
	return nil
}

func (postgres) envVariables(i Instance) []pair { return dbVariables(i, "pgsql", "laravel") }
func (postgres) credentials(i Instance) []pair  { return dbCredentials(i, "laravel") }
func (postgres) details(i Instance) []pair {
	return []pair{{"database", i.str("database", "laravel")}}
}
