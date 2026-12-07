package stackd

import (
	"bytes"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func testApp(t *testing.T) (*App, *bytes.Buffer) {
	t.Helper()
	home := t.TempDir()
	m := newManager(Paths{Home: home, Agents: home + "/LaunchAgents"}, Docker{Binary: "docker"})
	m.autostart.launchctl = func(string, string) {}
	out := &bytes.Buffer{}
	return &App{Version: "test", In: strings.NewReader(""), Out: out, Err: out, Dir: t.TempDir(), manager: m}, out
}

func save(t *testing.T, r Repository, instances ...Instance) {
	t.Helper()
	for _, i := range instances {
		if err := r.Save(i); err != nil {
			t.Fatal(err)
		}
	}
}

func equal(t *testing.T, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("\ngot  %#v\nwant %#v", got, want)
	}
}

func write(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}

func inst(service, name string, port int) Instance {
	return Instance{Service: service, Name: name, Port: port}
}

func TestRepository(t *testing.T) {
	a, _ := testApp(t)
	r := a.manager.repo
	save(t, r, inst("mailpit", "default", 1025))
	got, found, err := r.find("mailpit", "default")
	if err != nil || !found || got.Port != 1025 || got.Runtime != runtimeNative {
		t.Fatalf("unexpected %+v %v %v", got, found, err)
	}
	if err := r.Delete("mailpit", "default"); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := r.find("mailpit", "default"); found {
		t.Error("instance still registered")
	}
}

// Registries written by the PHP release must keep loading.
func TestReadsPHPRegistry(t *testing.T) {
	a, _ := testApp(t)
	write(t, a.manager.paths.registry(), `{"instances":[
		{"service":"valkey","name":"default","port":6379,"version":null,"options":[],"created_at":"2026-01-01T00:00:00+00:00"},
		{"service":"mailpit","name":"default","port":1025,"options":{"web_port":8025}}]}`)
	all, err := a.manager.repo.All()
	if err != nil || len(all) != 2 || all[1].webPort() != 8025 {
		t.Fatalf("unexpected %+v %v", all, err)
	}
}

func TestEnvFormatting(t *testing.T) {
	got := formatEnv([]pair{{"DB_HOST", "127.0.0.1"}, {"APP_NAME", "My App"}})
	equal(t, got, "DB_HOST=127.0.0.1\nAPP_NAME=\"My App\"")
}

func TestMergeEnvFile(t *testing.T) {
	path := t.TempDir() + "/.env"
	write(t, path, "APP_NAME=Checkeroni\nDB_CONNECTION=sqlite\nMAIL_MAILER=log")
	if err := mergeEnvFile(path, []pair{{"DB_CONNECTION", "mysql"}, {"MAIL_MAILER", "smtp"}, {"MAIL_PORT", "1025"}}); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	equal(t, string(data), "APP_NAME=Checkeroni\nDB_CONNECTION=mysql\nMAIL_MAILER=smtp\nMAIL_PORT=1025\n")
}

func TestCommands(t *testing.T) {
	a, out := testApp(t)
	for _, args := range [][]string{{}, {"create"}, {"start"}, {"stop"}, {"status"}, {"list"}, {"runtime"},
		{"autostart", "run"}, {"runtime", "docker"}} {
		if code := a.Run(args); code != 0 {
			t.Errorf("%v exited %d: %s", args, code, out)
		}
	}
	if got, _ := a.manager.settings.Runtime(); got != runtimeDocker {
		t.Error("runtime not saved", got)
	}
	for _, args := range [][]string{{"nope"}, {"create", "mailpit", "--docker", "--native"}, {"list", "--bogus"}, {"start", "oracle"}} {
		if a.Run(args) == 0 {
			t.Errorf("%v should fail", args)
		}
	}
}

func TestDoctor(t *testing.T) {
	original := probe
	probe = func(string) (bool, string) { return true, "Reachable (200)" }
	defer func() { probe = original }()
	a, out := testApp(t)
	if code := a.Run([]string{"doctor"}); code > 1 || !strings.Contains(out.String(), "passed") {
		t.Error(code, out)
	}
}

func TestConnectionURL(t *testing.T) {
	got, _ := connectionURL("mysql", 3306, "root", "", "stackd mysql:laravel")
	equal(t, got, "mysql://root@127.0.0.1:3306?env=local&name=stackd+mysql%3Alaravel")
	got, _ = connectionURL("redis", 6379, "", "", "stackd valkey:cache")
	equal(t, got, "redis://127.0.0.1:6379?env=local&name=stackd+valkey%3Acache")
}

func TestCredentials(t *testing.T) {
	equal(t, credentialSummary([]pair{{"username", "laravel"}, {"password", ""}}), "laravel / (empty)")
}

func TestNeededServices(t *testing.T) {
	cases := []struct {
		installed []string
		env       string
		want      []string
	}{
		{[]string{"mysql", "mailpit", "valkey"}, "DB_CONNECTION=sqlite", []string{"mysql", "valkey", "mailpit"}},
		{[]string{"mysql", "postgresql"}, "DB_CONNECTION=pgsql\n", []string{"postgresql"}},
		{[]string{"postgresql", "mysql"}, "DB_CONNECTION=sqlite\n", []string{"mysql"}},
		{[]string{"mysql", "postgresql"}, "DATABASE_URL=postgresql://laravel@127.0.0.1:5432/myapp\n", []string{"postgresql"}},
	}
	for _, c := range cases {
		a, _ := testApp(t)
		for _, s := range c.installed {
			save(t, a.manager.repo, inst(s, "default", defaultPorts[s]))
		}
		env := a.Dir + "/.env"
		write(t, env, c.env)
		got, err := neededServices(a.manager.repo, env)
		if err != nil {
			t.Fatal(err)
		}
		equal(t, got, c.want)
	}
}

func TestNextJSDetection(t *testing.T) {
	dir := t.TempDir()
	write(t, dir+"/package.json", `{"dependencies":{"next":"15.0.0"}}`)
	equal(t, framework(dir), frameworkNextJS)
	equal(t, envPath(dir), dir+"/.env")
	write(t, dir+"/.env.local", "A=1\n")
	equal(t, envPath(dir), dir+"/.env.local")
	write(t, dir+"/.env", "A=1\n")
	equal(t, envPath(dir), dir+"/.env")
}

func TestNextJSMapping(t *testing.T) {
	got := forFramework(frameworkNextJS, []pair{
		{"DB_CONNECTION", "pgsql"}, {"DB_HOST", "127.0.0.1"}, {"DB_PORT", "5432"}, {"DB_DATABASE", "my_app"},
		{"DB_USERNAME", "laravel"}, {"DB_PASSWORD", ""}, {"REDIS_HOST", "127.0.0.1"}, {"REDIS_PORT", "6379"},
		{"MAIL_HOST", "127.0.0.1"}, {"MAIL_PORT", "1025"}, {"CACHE_STORE", "redis"},
	})
	equal(t, got[0], pair{"DATABASE_URL", "postgresql://laravel@127.0.0.1:5432/my_app?schema=public"})
	equal(t, len(got), 13)
	if _, ok := lookup(got, "CACHE_STORE"); ok {
		t.Error("CACHE_STORE should be dropped")
	}
}

func TestEnvCommandWritesNextJSFile(t *testing.T) {
	a, out := testApp(t)
	i := inst("mailpit", "default", 1025)
	i.Options = Options{"web_port": 8025}
	save(t, a.manager.repo, i)
	write(t, a.Dir+"/package.json", `{"dependencies":{"next":"15.0.0"}}`)
	if a.Run([]string{"env"}) != 0 {
		t.Fatal(out)
	}
	data, _ := os.ReadFile(a.Dir + "/.env")
	if !strings.Contains(string(data), "EMAIL_SERVER=smtp://127.0.0.1:1025") || strings.Contains(string(data), "MAIL_MAILER") {
		t.Error(string(data))
	}
}

func TestHomebrewConflicts(t *testing.T) {
	equal(t, filterConflicts([]string{"mysql", "mysql@8.4", "mysql-client", "redis"}, "mysql"), []string{"mysql", "mysql@8.4"})
	equal(t, filterConflicts([]string{"mysql", "redis", "valkey"}, "valkey"), []string{"redis", "valkey"})
	equal(t, filterConflicts([]string{"redis", "mysql", "postgresql@16", "openssl@3"}, ""), []string{"mysql", "postgresql@16", "redis"})
}

func TestDatabaseName(t *testing.T) {
	equal(t, databaseNameFor("/tmp/checkeroni"), "checkeroni")
	equal(t, databaseNameFor("/tmp/My App!"), "My_App")
	equal(t, databaseNameFor("/tmp/123site"), "db_123site")
}

func TestUnsafeNames(t *testing.T) {
	for _, name := range []string{"../outside", "cache;touch", "", "a\n"} {
		if _, err := inst("mysql", name, 3306).normalize(); err == nil {
			t.Errorf("%q accepted", name)
		}
	}
}

func TestReservedPorts(t *testing.T) {
	a, _ := testApp(t)
	i := inst("mailpit", "default", 1025)
	i.Options = Options{"web_port": 8025}
	save(t, a.manager.repo, i)
	for _, port := range []int{1025, 8025, 80} {
		if a.manager.repo.isPortAvailable(port) {
			t.Error("available", port)
		}
	}
}

func TestPIDFiles(t *testing.T) {
	path := t.TempDir() + "/pid"
	self := strconv.Itoa(os.Getpid())
	for _, stale := range []string{"9999999", "1e2", `{"pid":` + self + `,"command":"no_such_binary_12345"}`} {
		write(t, path, stale)
		if processRunning(path) || exists(path) {
			t.Error("stale file kept", stale)
		}
	}
	// A live PID without a command counts as running but must never be signalled.
	for _, legacy := range []string{self, `{"pid":` + self + `}`} {
		write(t, path, legacy)
		if !processRunning(path) {
			t.Error("not running", legacy)
		}
		if err := stopProcess(path); err != nil || exists(path) {
			t.Error("pid file kept", err)
		}
	}
}

func TestStartAndStopProcess(t *testing.T) {
	dir := t.TempDir()
	if err := startProcess([]string{"/bin/sleep", "30"}, dir+"/pid", dir+"/log"); err != nil {
		t.Fatal(err)
	}
	meta, ok := readPIDFile(dir + "/pid")
	defer stopProcess(dir + "/pid")
	if !ok || !pidExists(meta.PID) {
		t.Fatal("not started")
	}
	// Allow the nice/taskpolicy wrappers to exec the target.
	for range 100 {
		if processMatches(meta.PID, "/bin/sleep") {
			break
		}
	}
	if err := stopProcess(dir + "/pid"); err != nil {
		t.Fatal(err)
	}
	if processMatches(meta.PID, "/bin/sleep") {
		t.Error("still running")
	}
}

func TestAutostartFiles(t *testing.T) {
	a, _ := testApp(t)
	if err := a.manager.autostart.Add("mysql", "default"); err != nil {
		t.Fatal(err)
	}
	script, _ := os.ReadFile(a.manager.paths.Home + "/autostart.sh")
	plist, _ := os.ReadFile(a.manager.paths.plist())
	if !strings.Contains(string(script), "'autostart' 'run'") || bareStackd.Match(script) {
		t.Error(string(script))
	}
	for _, key := range []string{"PATH", "HOME", "RunAtLoad"} {
		if !strings.Contains(string(plist), "<key>"+key+"</key>") {
			t.Error("missing", key)
		}
	}
}

func TestDockerSpecs(t *testing.T) {
	a, _ := testApp(t)
	i := inst("mysql", "default", 3306)
	i.Runtime = runtimeDocker
	d := Docker{Binary: "docker"}
	got, err := d.runCommand(i, DockerSpec{Image: "mysql:8.4", Ports: []portMap{{3306, 3306}},
		Env: []pair{{"MYSQL_ALLOW_EMPTY_PASSWORD", "yes"}}, Volumes: []pair{{"/tmp/m", "/var/lib/mysql"}}})
	if err != nil {
		t.Fatal(err)
	}
	equal(t, got, []string{"docker", "run", "-d", "--name", "stackd-mysql-default",
		"--label", "com.stackd.managed=1", "--label", "com.stackd.instance=mysql:default", "--restart", "no",
		"-p", "127.0.0.1:3306:3306", "-e", "MYSQL_ALLOW_EMPTY_PASSWORD=yes", "-v", "/tmp/m:/var/lib/mysql", "mysql:8.4"})

	pg := inst("postgresql", "default", 5432)
	equal(t, a.manager.services["postgresql"].dockerSpec(pg).Image, "postgres:18")
	equal(t, a.manager.services["postgresql"].dockerSpec(pg).Volumes[0].Value, "/var/lib/postgresql")
	pg.Version = "16"
	equal(t, a.manager.services["postgresql"].dockerSpec(pg).Volumes[0].Value, "/var/lib/postgresql/data")

	client, err := mysql{base{a.manager.env}}.family().clientCommand(i, "-e", "SELECT 1")
	if err != nil {
		t.Fatal(err)
	}
	equal(t, client, []string{"docker", "exec", "stackd-mysql-default", "mysql", "-uroot", "-e", "SELECT 1"})
	if slices.ContainsFunc(a.manager.services["mysql"].details(i), func(p pair) bool { return p.Key == "socket" }) {
		t.Error("docker instance has a socket")
	}
}
