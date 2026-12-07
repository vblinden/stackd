package stackd

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const (
	frameworkLaravel = "laravel"
	frameworkNextJS  = "nextjs"
)

var databaseServices = []string{"mysql", "mariadb", "postgresql"}

func isNextJSProject(dir string) bool {
	data, err := os.ReadFile(dir + "/package.json")
	if err != nil {
		return false
	}
	var pkg struct {
		Dependencies    map[string]any `json:"dependencies"`
		DevDependencies map[string]any `json:"devDependencies"`
	}
	if json.Unmarshal(data, &pkg) != nil {
		return false
	}
	_, a := pkg.Dependencies["next"]
	_, b := pkg.DevDependencies["next"]
	return a || b
}

// framework identifies the project in dir, or returns "".
func framework(dir string) string {
	if exists(dir+"/artisan") && exists(dir+"/.env") {
		return frameworkLaravel
	}
	if isNextJSProject(dir) {
		return frameworkNextJS
	}
	return ""
}

func envPath(dir string) string {
	if isNextJSProject(dir) && !exists(dir+"/.env") && exists(dir+"/.env.local") {
		return dir + "/.env.local"
	}
	return dir + "/.env"
}

// neededServices lists installed services, with at most one database.
func neededServices(repo Repository, envFiles ...string) ([]string, error) {
	var databases, services []string
	for _, t := range serviceTypes {
		_, found, err := repo.defaultFor(t)
		if err != nil {
			return nil, err
		}
		switch {
		case !found:
		case slices.Contains(databaseServices, t):
			databases = append(databases, t)
		default:
			services = append(services, t)
		}
	}
	if len(databases) > 0 {
		var contents []string
		for _, f := range envFiles {
			if data, err := os.ReadFile(f); err == nil {
				contents = append(contents, string(data))
			}
		}
		services = append([]string{pickDatabase(strings.Join(contents, "\n"), databases)}, services...)
	}
	return services, nil
}

var (
	connectionLine = regexp.MustCompile(`(?m)^DB_CONNECTION=(.*)$`)
	urlLine        = regexp.MustCompile(`(?m)^(?:DATABASE_URL|POSTGRES_URL)=(.*)$`)
)

var connectionNames = map[string]string{
	"mysql": "mysql", "mariadb": "mariadb", "pgsql": "postgresql", "postgresql": "postgresql", "postgres": "postgresql",
}

func pickDatabase(contents string, installed []string) string {
	const trim = " \t\r\"'"
	if m := connectionLine.FindStringSubmatch(contents); m != nil {
		if s := connectionNames[strings.ToLower(strings.Trim(m[1], trim))]; slices.Contains(installed, s) {
			return s
		}
	}
	if m := urlLine.FindStringSubmatch(contents); m != nil {
		if u, err := url.Parse(strings.Trim(m[1], trim)); err == nil {
			scheme := strings.ToLower(u.Scheme)
			s := connectionNames[scheme]
			if scheme == "mysql" && !slices.Contains(installed, "mysql") {
				s = "mariadb"
			}
			if slices.Contains(installed, s) {
				return s
			}
		}
	}
	return installed[0]
}

// set replaces the value for key in place, or appends it.
func set(vars []pair, key, value string) []pair {
	for n := range vars {
		if vars[n].Key == key {
			vars[n].Value = value
			return vars
		}
	}
	return append(vars, pair{key, value})
}

func lookup(vars []pair, key string) (string, bool) {
	for _, v := range vars {
		if v.Key == key {
			return v.Value, true
		}
	}
	return "", false
}

func rawURLEncode(s string) string { return strings.ReplaceAll(url.QueryEscape(s), "+", "%20") }

// forFramework renames variables to the framework's conventions.
func forFramework(name string, vars []pair) []pair {
	if name != frameworkNextJS {
		return vars
	}
	var out []pair
	get := func(key string) string { v, _ := lookup(vars, key); return v }
	has := func(keys ...string) bool {
		for _, k := range keys {
			if _, ok := lookup(vars, k); !ok {
				return false
			}
		}
		return true
	}
	add := func(key, value string) { out = append(out, pair{key, value}) }
	keep := func(keys ...string) {
		for _, k := range keys {
			if has(k) {
				add(k, get(k))
			}
		}
	}

	if has("DB_HOST", "DB_PORT", "DB_DATABASE") {
		scheme, suffix := "mysql", ""
		if c := get("DB_CONNECTION"); c == "pgsql" || c == "postgresql" {
			scheme, suffix = "postgresql", "?schema=public"
		}
		auth := rawURLEncode(get("DB_USERNAME"))
		if p := get("DB_PASSWORD"); p != "" {
			auth += ":" + rawURLEncode(p)
		}
		add("DATABASE_URL", scheme+"://"+auth+"@"+get("DB_HOST")+":"+get("DB_PORT")+"/"+rawURLEncode(get("DB_DATABASE"))+suffix)
		for _, k := range []string{"DB_HOST", "DB_PORT", "DB_DATABASE", "DB_USERNAME", "DB_PASSWORD"} {
			add(k, get(k))
		}
	}
	if has("REDIS_HOST", "REDIS_PORT") {
		add("REDIS_URL", "redis://"+get("REDIS_HOST")+":"+get("REDIS_PORT"))
		keep("REDIS_HOST", "REDIS_PORT")
	}
	if has("MAIL_HOST", "MAIL_PORT") {
		add("SMTP_HOST", get("MAIL_HOST"))
		add("SMTP_PORT", get("MAIL_PORT"))
		add("EMAIL_SERVER", "smtp://"+get("MAIL_HOST")+":"+get("MAIL_PORT"))
		from := "hello@example.com"
		if has("MAIL_FROM_ADDRESS") {
			from = get("MAIL_FROM_ADDRESS")
		}
		add("EMAIL_FROM", from)
	}
	keep("STACKD_MAILPIT_WEB")
	if has("MEILISEARCH_HOST") {
		key := get("MEILISEARCH_KEY")
		if key == "null" {
			key = ""
		}
		add("MEILISEARCH_HOST", get("MEILISEARCH_HOST"))
		add("MEILISEARCH_API_KEY", key)
		add("NEXT_PUBLIC_MEILISEARCH_HOST", get("MEILISEARCH_HOST"))
	}
	keep("AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_DEFAULT_REGION", "AWS_BUCKET",
		"AWS_ENDPOINT", "AWS_USE_PATH_STYLE_ENDPOINT", "STACKD_MINIO_CONSOLE")
	return out
}

var (
	needsQuotes = regexp.MustCompile(`\s|#|"|\\`)
	envEscaper  = strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	lineBreak   = regexp.MustCompile(`\r\n|\n|\r`)
)

func envLine(v pair) string {
	value := v.Value
	if value == "" || needsQuotes.MatchString(value) {
		value = `"` + envEscaper.Replace(value) + `"`
	}
	return v.Key + "=" + value
}

func formatEnv(vars []pair) string {
	lines := make([]string, len(vars))
	for n, v := range vars {
		lines[n] = envLine(v)
	}
	return strings.Join(lines, "\n")
}

func mergeEnvFile(path string, vars []pair) error {
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	var lines []string
	if existing := strings.TrimRight(string(data), " \t\r\n"); existing != "" {
		lines = lineBreak.Split(existing, -1)
	}
	for _, v := range vars {
		n := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, v.Key+"=") })
		if n >= 0 {
			lines[n] = envLine(v)
		} else {
			lines = append(lines, envLine(v))
		}
	}
	return os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644)
}

var unsafeChars = regexp.MustCompile(`[^A-Za-z0-9_]`)

// databaseNameFor derives a database name from a project directory.
func databaseNameFor(dir string) string {
	name := strings.Trim(unsafeChars.ReplaceAllString(filepath.Base(dir), "_"), "_")
	if name == "" {
		return "laravel"
	}
	if name[0] >= '0' && name[0] <= '9' {
		name = "db_" + name
	}
	return name[:min(len(name), 63)]
}

func displayCredentials(creds []pair) []pair {
	out := slices.Clone(creds)
	for n := range out {
		if out[n].Value == "" {
			out[n].Value = "(empty)"
		}
	}
	return out
}

func credentialSummary(creds []pair) string {
	shown := displayCredentials(creds)
	user, hasUser := lookup(shown, "username")
	password, hasPassword := lookup(shown, "password")
	if hasUser && hasPassword {
		return user + " / " + password
	}
	parts := make([]string, len(shown))
	for n, c := range shown {
		parts[n] = c.Key + ": " + c.Value
	}
	return strings.Join(parts, " · ")
}
