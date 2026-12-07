package stackd

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
)

// App is the command line interface.
type App struct {
	Version     string
	In          io.Reader
	Out, Err    io.Writer
	Dir         string
	Interactive bool
	manager     Manager
}

// NewApp wires the CLI to the real terminal and home directory.
func NewApp() *App {
	dir, _ := os.Getwd()
	return &App{
		Version: "dev", In: os.Stdin, Out: os.Stdout, Err: os.Stderr, Dir: dir,
		Interactive: isTTY(os.Stdin) && isTTY(os.Stdout),
		manager:     newManager(defaultPaths(), Docker{}),
	}
}

// ask reads a yes/no answer, one byte at a time so no input is swallowed.
func ask(in io.Reader, out io.Writer, question string, fallback bool) bool {
	hint := "[y/N]"
	if fallback {
		hint = "[Y/n]"
	}
	fmt.Fprintf(out, "%s %s ", question, hint)
	switch strings.ToLower(readLine(in)) {
	case "y", "yes":
		return true
	case "n", "no":
		return false
	}
	return fallback
}

func readLine(in io.Reader) string {
	var b strings.Builder
	buf := make([]byte, 1)
	for {
		n, err := in.Read(buf)
		if n == 1 && buf[0] != '\n' {
			b.WriteByte(buf[0])
		}
		if err != nil || (n == 1 && buf[0] == '\n') {
			return strings.TrimSpace(b.String())
		}
	}
}

func (a *App) paint(code, text string) string {
	if f, ok := a.Out.(*os.File); !ok || !isTTY(f) || os.Getenv("NO_COLOR") != "" {
		return text
	}
	return "\033[" + code + "m" + text + "\033[0m"
}

func (a *App) info(format string, args ...any) {
	fmt.Fprintf(a.Out, "  "+format+"\n", args...)
}

type input struct {
	args  []string
	flags map[string]string
}

func (in input) arg(n int) string {
	if n < len(in.args) {
		return in.args[n]
	}
	return ""
}

func (in input) has(flag string) bool { _, ok := in.flags[flag]; return ok }

type command struct {
	name, usage, description string
	maxArgs                  int
	values, switches         []string
	run                      func(*App, input) error
}

var errFailed = errors.New("") // already reported

func commands() []command {
	const target = "<service> [name]"
	return []command{
		{"autostart", "<action> [service] [name]", "Manage start at login", 3, nil, nil, (*App).autostart},
		{"create", "[service]", "Create a service instance", 1, []string{"name", "port", "service-version"}, []string{"docker", "native"}, (*App).create},
		{"delete", target, "Delete a service instance and its data", 2, nil, nil, (*App).delete},
		{"doctor", "", "Check whether stackd and its dependencies are healthy", 0, nil, nil, (*App).doctor},
		{"env", "[service] [name]", "Write .env lines for installed services (use --show to print)", 2, nil, []string{"show"}, (*App).env},
		{"list", "", "List all service instances", 0, nil, nil, (*App).list},
		{"logs", target, "Show logs for a service instance", 2, nil, []string{"follow"}, (*App).logs},
		{"open", target, "Open a database in TablePlus or web UI in the browser", 2, nil, nil, (*App).open},
		{"restart", target, "Restart a service instance", 2, nil, nil, (*App).restart},
		{"runtime", "[native|docker]", "Show or set the default instance runtime", 1, nil, nil, (*App).runtime},
		{"start", "[service] [name]", "Start an instance, or all instances", 2, nil, nil, (*App).start},
		{"status", "", "Show status of all service instances", 0, nil, nil, (*App).status},
		{"stop", "[service] [name]", "Stop an instance, or all instances", 2, nil, nil, (*App).stop},
	}
}

var aliases = map[string]string{"add": "create", "remove": "delete", "uninstall": "delete"}

func parse(c command, args []string) (input, error) {
	in := input{flags: map[string]string{}}
	for n := 0; n < len(args); n++ {
		flag, ok := strings.CutPrefix(args[n], "--")
		if !ok {
			if strings.HasPrefix(args[n], "-") {
				return in, fmt.Errorf("The \"%s\" option does not exist.", args[n])
			}
			in.args = append(in.args, args[n])
			continue
		}
		name, value, inline := strings.Cut(flag, "=")
		switch {
		case slices.Contains(c.switches, name) && !inline:
		case slices.Contains(c.values, name):
			if !inline {
				if n+1 >= len(args) {
					return in, fmt.Errorf("The \"--%s\" option requires a value.", name)
				}
				n++
				value = args[n]
			}
		default:
			return in, fmt.Errorf("The \"--%s\" option does not exist.", flag)
		}
		in.flags[name] = value
	}
	if len(in.args) > c.maxArgs {
		return in, fmt.Errorf("Too many arguments for \"%s\".", c.name)
	}
	return in, nil
}

// Run executes one command and returns the process exit code.
func (a *App) Run(args []string) int {
	if len(args) == 0 {
		if err := a.services(true); err != nil {
			fmt.Fprintln(a.Err, "  "+err.Error())
			return 1
		}
		a.help()
		return 0
	}
	name := args[0]
	switch name {
	case "help", "--help", "-h":
		a.help()
		return 0
	case "--version", "-V":
		fmt.Fprintln(a.Out, "stackd "+a.Version)
		return 0
	}
	if target, ok := aliases[name]; ok {
		name = target
	}
	for _, c := range commands() {
		if c.name != name {
			continue
		}
		if slices.Contains(args[1:], "--help") || slices.Contains(args[1:], "-h") {
			a.info("Usage: stackd %s %s", c.name, c.usage)
			a.info("%s", c.description)
			return 0
		}
		in, err := parse(c, args[1:])
		if err == nil {
			err = c.run(a, in)
		}
		if err != nil {
			if err != errFailed {
				fmt.Fprintln(a.Err, "  "+err.Error())
			}
			return 1
		}
		return 0
	}
	fmt.Fprintf(a.Err, "  Command \"%s\" is not defined.\n", args[0])
	return 1
}

func (a *App) help() {
	a.info("%s", a.paint("1", "stackd "+a.Version))
	a.info("Usage: stackd <command> [options]\n")
	w := tabwriter.NewWriter(a.Out, 0, 0, 2, ' ', 0)
	for _, c := range commands() {
		fmt.Fprintf(w, "  %s %s\t%s\n", c.name, c.usage, c.description)
	}
	w.Flush()
}

func serviceArg(in input) (string, error) {
	name := strings.ToLower(in.arg(0))
	if name == "" {
		return "", errors.New("Service type is required.")
	}
	if !slices.Contains(serviceTypes, name) {
		return "", fmt.Errorf("Unknown service [%s]. Available: %s", name, strings.Join(serviceOrder, ", "))
	}
	return name, nil
}

// target resolves the <service> [name] arguments.
func (a *App) target(in input) (Instance, error) {
	service, err := serviceArg(in)
	if err != nil {
		return Instance{}, err
	}
	return a.manager.Resolve(service, in.arg(1))
}

func (a *App) listServices() {
	a.info("%s", a.paint("1", "Available services"))
	for _, t := range serviceTypes {
		a.info("%-12s %-12s :%d", t, a.manager.services[t].displayName(), defaultPorts[t])
	}
	a.info("\n  Usage: stackd create mysql --name=laravel")
}

func (a *App) chooseService() (string, error) {
	a.info("Create a service")
	for n, t := range serviceTypes {
		a.info("%d) %s (:%d)", n+1, a.manager.services[t].displayName(), defaultPorts[t])
	}
	fmt.Fprint(a.Out, "  Which service? ")
	answer := readLine(a.In)
	if n, err := strconv.Atoi(answer); err == nil && n >= 1 && n <= len(serviceTypes) {
		return serviceTypes[n-1], nil
	}
	return serviceArg(input{args: []string{answer}})
}

func (a *App) create(in input) error {
	var service string
	var err error
	switch {
	case in.arg(0) != "":
		service, err = serviceArg(in)
	case !a.Interactive:
		a.listServices()
		return nil
	default:
		service, err = a.chooseService()
	}
	if err != nil {
		return err
	}
	req := createRequest{Service: service, Name: in.flags["name"], Version: in.flags["service-version"]}
	switch {
	case in.has("docker") && in.has("native"):
		return errors.New("Use either --docker or --native, not both.")
	case in.has("docker"):
		req.Runtime = runtimeDocker
	case in.has("native"):
		req.Runtime = runtimeNative
	}
	if in.has("port") {
		if req.Port, err = strconv.Atoi(in.flags["port"]); err != nil || req.Port < 1 {
			return errors.New("The port must be a positive number.")
		}
	}

	if found := installedConflicts(service); len(found) > 0 {
		list := strings.Join(found, ", ")
		a.info("Homebrew has %s installed, which often conflicts with stackd on the same ports.", list)
		if !a.Interactive {
			return errors.New("Uninstall conflicting Homebrew packages first: brew uninstall --force " + list)
		}
		if !ask(a.In, a.Out, "Uninstall "+list+" with Homebrew so stackd can manage this service?", true) {
			return errors.New("Create cancelled. Uninstall conflicting packages later with: brew uninstall --force " + list)
		}
		if err := uninstallFormulas(found); err != nil {
			return err
		}
		a.info("Homebrew packages removed.")
	}

	atLogin := a.Interactive && ask(a.In, a.Out, "Start this service at login?", false)
	instance, err := a.manager.Create(req)
	if err != nil {
		return err
	}
	a.info("Created and started %s (%s) on %d", instance.ID(), instance.Runtime, instance.Port)
	for _, c := range displayCredentials(a.manager.services[service].credentials(instance)) {
		a.info("%s%s: %s", strings.ToUpper(c.Key[:1]), c.Key[1:], c.Value)
	}
	if atLogin {
		if err := a.manager.autostart.Add(instance.Service, instance.Name); err != nil {
			return err
		}
		a.info("Added %s to start at login.", instance.ID())
	}
	return nil
}

func label(service, name string) string { return strings.TrimSpace(service + " " + name) }

// each applies action to every instance, reporting failures individually.
func (a *App) each(verb string, action func(Instance) error) error {
	all, err := a.manager.repo.All()
	if err != nil {
		return err
	}
	if len(all) == 0 {
		a.info("No instances found.")
		return nil
	}
	failed := false
	for _, i := range all {
		if err := action(i); err != nil {
			fmt.Fprintf(a.Err, "  Failed to %s %s: %s\n", verb, i.ID(), err)
			failed = true
		}
	}
	if failed {
		return errFailed
	}
	return nil
}

func (a *App) start(in input) error {
	if in.arg(0) == "" {
		return a.each("start", func(i Instance) error {
			if a.manager.isRunning(i) {
				a.info("%s is already running", i.ID())
				return nil
			}
			if err := a.manager.startInstance(i); err != nil {
				return err
			}
			a.info("Started %s", i.ID())
			return nil
		})
	}
	i, err := a.target(in)
	if err != nil {
		return err
	}
	if err := a.manager.startInstance(i); err != nil {
		return err
	}
	a.info("Started %s", label(i.Service, in.arg(1)))
	return nil
}

func (a *App) stop(in input) error {
	stop := func(i Instance) error {
		if err := a.manager.stopInstance(i); err != nil {
			return err
		}
		a.info("Stopped %s", i.ID())
		return nil
	}
	if in.arg(0) == "" {
		return a.each("stop", stop)
	}
	i, err := a.target(in)
	if err != nil {
		return err
	}
	return stop(i)
}

func (a *App) restart(in input) error {
	i, err := a.target(in)
	if err != nil {
		return err
	}
	if err := a.manager.restart(i); err != nil {
		return err
	}
	a.info("Restarted %s", label(i.Service, in.arg(1)))
	return nil
}

func (a *App) delete(in input) error {
	service, err := serviceArg(in)
	if err != nil {
		return err
	}
	if !ask(a.In, a.Out, "This will permanently delete the instance and its data. Continue?", false) {
		return nil
	}
	i, err := a.manager.Resolve(service, in.arg(1))
	if err != nil {
		return err
	}
	if err := a.manager.delete(i); err != nil {
		return err
	}
	a.info("Deleted %s", label(service, in.arg(1)))
	return nil
}

func (a *App) list(input) error {
	all, err := a.manager.repo.All()
	if err != nil {
		return err
	}
	if len(all) == 0 {
		a.info("No instances found.")
		return nil
	}
	w := tabwriter.NewWriter(a.Out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "  Instance\tPort\tVersion\tRuntime\tState\tCreated")
	for _, i := range all {
		fmt.Fprintf(w, "  %s\t%d\t%s\t%s\t%s\t%s\n", i.ID(), i.Port, versionOr(i, "latest"), i.Runtime,
			either(a.manager.isRunning(i), "running", "stopped"), i.CreatedAt)
	}
	return w.Flush()
}

func (a *App) status(input) error { return a.services(false) }

func (a *App) services(runningOnly bool) error {
	all, err := a.manager.repo.All()
	if err != nil {
		return err
	}
	a.info("%s", a.paint("1", "Services"))
	if len(all) == 0 {
		a.info("No instances yet. Run stackd create to get started.\n")
		return nil
	}
	stopped, shown := 0, 0
	w := tabwriter.NewWriter(a.Out, 0, 0, 2, ' ', 0)
	for _, i := range all {
		running := a.manager.isRunning(i)
		if !running {
			stopped++
			if runningOnly {
				continue
			}
		}
		svc, err := a.manager.service(i.Service)
		if err != nil {
			return err
		}
		shown++
		fmt.Fprintf(w, "  %s %s\t%s\t%s:%d\t%s\t%s", either(running, "●", "○"), i.Service, i.Name,
			bindAddress, i.Port, i.Runtime, credentialSummary(svc.credentials(i)))
		if !runningOnly {
			fmt.Fprintf(w, "\t%s", either(running, "running", "stopped"))
		}
		fmt.Fprintln(w)
	}
	w.Flush()
	switch {
	case shown == 0:
		a.info("No services running. %d stopped", stopped)
	case runningOnly && stopped > 0:
		a.info("%d stopped · stackd status", stopped)
	}
	fmt.Fprintln(a.Out)
	return nil
}

func (a *App) runtime(in input) error {
	if choice := in.arg(0); choice != "" {
		if err := a.manager.settings.SetRuntime(choice); err != nil {
			return err
		}
	}
	current, err := a.manager.settings.Runtime()
	if err != nil {
		return err
	}
	if in.arg(0) == "" {
		a.info("Runtime: %s", current)
	} else {
		a.info("Runtime set to %s. New instances will use this runtime.", current)
	}
	return nil
}

// stream runs a command attached to the CLI's output.
func (a *App) stream(args []string) error {
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdout, cmd.Stderr = a.Out, a.Err
	return cmd.Run()
}

func (a *App) logs(in input) error {
	i, err := a.target(in)
	if err != nil {
		return err
	}
	follow := in.has("follow")
	if i.isDocker() {
		command, err := a.manager.docker.logsCommand(i, follow)
		if err != nil {
			return err
		}
		if a.stream(command) != nil && !follow {
			a.info("No Docker logs yet. Start the service first.")
		}
		return nil
	}
	file := a.manager.paths.outputLog(i)
	if found, _ := filepath.Glob(a.manager.paths.logs(i) + "/*.log"); len(found) > 0 {
		file = found[0]
	}
	if !exists(file) {
		a.info("No log file found yet. Start the service first.")
		return nil
	}
	if follow {
		return a.stream([]string{"tail", "-f", file})
	}
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(a.Out, bufio.NewReader(f))
	return err
}

func (a *App) open(in input) error {
	i, err := a.target(in)
	if err != nil {
		return err
	}
	if !a.manager.isRunning(i) {
		if err := a.manager.startInstance(i); err != nil {
			return err
		}
		a.info("Started %s", i.ID())
	}
	if slices.Contains(databaseServices, i.Service) || i.Service == "valkey" {
		if err := openDatabase(i); err != nil {
			return err
		}
		a.info("Opened database client.")
		return nil
	}
	url := a.manager.services[i.Service].openURL(i)
	if url == "" {
		return fmt.Errorf("%s does not have a web interface.", i.Service)
	}
	if err := openTarget(url); err != nil {
		return err
	}
	a.info("Opened %s", url)
	return nil
}

// projectEnv returns an instance's variables, pointed at the project database.
func (a *App) projectEnv(i Instance) ([]pair, error) {
	svc, err := a.manager.service(i.Service)
	if err != nil {
		return nil, err
	}
	vars := svc.envVariables(i)
	db, ok := svc.(databaseService)
	if _, has := lookup(vars, "DB_DATABASE"); !ok || !has {
		return vars, nil
	}
	name := databaseNameFor(a.Dir)
	if err := a.manager.ensureRunning(i); err != nil {
		return nil, err
	}
	found, err := db.databaseExists(i, name)
	if err != nil {
		return nil, err
	}
	if !found {
		if a.Interactive && !ask(a.In, a.Out, "Database ["+name+"] does not exist on "+i.ID()+". Create it?", true) {
			return nil, fmt.Errorf("Database [%s] does not exist. Create it or choose another project folder name.", name)
		}
		if err := db.createDatabase(i, name); err != nil {
			return nil, err
		}
		a.info("Created database [%s] on %s.", name, i.ID())
	}
	return set(vars, "DB_DATABASE", name), nil
}

func (a *App) env(in input) error {
	var targets []Instance
	if in.arg(0) != "" {
		i, err := a.target(in)
		if err != nil {
			return err
		}
		targets = []Instance{i}
	} else {
		services, err := neededServices(a.manager.repo, a.Dir+"/.env", a.Dir+"/.env.local")
		if err != nil {
			return err
		}
		for _, s := range services {
			i, err := a.manager.Resolve(s, "")
			if err != nil {
				return err
			}
			targets = append(targets, i)
		}
		if len(targets) == 0 {
			return errors.New("No stackd instances found. Create one with: stackd create")
		}
	}
	var vars []pair
	for _, i := range targets {
		chunk, err := a.projectEnv(i)
		if err != nil {
			return err
		}
		for _, v := range chunk {
			vars = set(vars, v.Key, v.Value)
		}
	}
	name := framework(a.Dir)
	vars = forFramework(name, vars)
	if in.has("show") {
		fmt.Fprintln(a.Out, formatEnv(vars))
		return nil
	}
	if name == "" {
		return errors.New("Not inside a Laravel or Next.js project (artisan + .env, or package.json with next).")
	}
	path := envPath(a.Dir)
	if err := mergeEnvFile(path, vars); err != nil {
		return err
	}
	a.info("Updated %s with stackd service configuration.", path[strings.LastIndex(path, "/")+1:])
	return nil
}

func (a *App) autostart(in input) error {
	action := in.arg(0)
	auto := a.manager.autostart
	switch action {
	case "enable":
		if err := auto.Enable(); err != nil {
			return err
		}
		a.info("Autostart enabled via LaunchAgent.")
	case "disable":
		if err := auto.Disable(); err != nil {
			return err
		}
		a.info("Autostart disabled.")
	case "add", "remove":
		service, err := serviceArg(input{args: []string{in.arg(1)}})
		if err != nil {
			return err
		}
		name := in.arg(2)
		if name == "" {
			name = "default"
		}
		if !instanceName.MatchString(name) {
			return fmt.Errorf("Invalid instance name [%s].", name)
		}
		if action == "remove" {
			if err := auto.Remove(service, name); err != nil {
				return err
			}
			a.info("Removed %s:%s from autostart.", service, name)
			return nil
		}
		if !auto.enabled() {
			if err := auto.Enable(); err != nil {
				return err
			}
		}
		if err := auto.Add(service, name); err != nil {
			return err
		}
		a.info("Added %s:%s to autostart.", service, name)
	case "list":
		entries := auto.List()
		if len(entries) == 0 {
			a.info("No autostart entries configured.")
			return nil
		}
		a.info("Instance")
		for _, e := range entries {
			a.info("%s", e)
		}
	case "run":
		return a.autostartRun()
	default:
		return errors.New("Invalid action. Use: enable, disable, add, remove, list, run")
	}
	return nil
}

func (a *App) autostartRun() error {
	var failed error
	for _, entry := range a.manager.autostart.List() {
		service, name, ok := strings.Cut(entry, ":")
		if !ok {
			fmt.Fprintf(a.Err, "Invalid autostart entry [%s]\n", entry)
			failed = errFailed
			continue
		}
		i, err := a.manager.Resolve(service, name)
		if err == nil {
			err = a.manager.ensureRunning(i)
		}
		if err != nil {
			fmt.Fprintf(a.Err, "Failed to start %s: %s\n", entry, err)
			failed = errFailed
		}
	}
	return failed
}

func (a *App) doctor(input) error {
	checks, err := doctor(a.manager)
	if err != nil {
		return err
	}
	a.info("%s", a.paint("1", "stackd doctor"))
	group := ""
	counts := map[status]int{}
	icons := map[status]string{pass: a.paint("32", "✓"), warn: a.paint("33", "!"), fail: a.paint("31", "✗")}
	for _, c := range checks {
		if c.group != group {
			group = c.group
			a.info("\n  %s", group)
		}
		counts[c.status]++
		a.info("%s %s  %s", icons[c.status], c.label, c.message)
	}
	a.info("\n  %d passed %d warnings %d failed", counts[pass], counts[warn], counts[fail])
	if counts[fail] > 0 {
		return errFailed
	}
	return nil
}
