package stackd

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

var httpClient = &http.Client{
	Timeout: 10 * time.Minute,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" {
			return errors.New("refusing a redirect away from HTTPS")
		}
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		return nil
	},
}

// step announces a long-running task on interactive terminals.
func step(message string, fn func() error) error {
	if isTTY(os.Stderr) {
		fmt.Fprintf(os.Stderr, "  ⠿ %s\n", message)
	}
	return fn()
}

func isTTY(f *os.File) bool {
	info, err := f.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	null, err := os.Stat(os.DevNull)
	return err != nil || !os.SameFile(info, null)
}

func checksum(file string) (string, error) {
	f, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	_, err = io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), err
}

func verify(file, want, label string) error {
	if want == "" {
		return nil
	}
	got, err := checksum(file)
	if err != nil || !strings.EqualFold(got, want) {
		return fmt.Errorf("Checksum verification failed for %s.", label)
	}
	return nil
}

func download(url, destination, label, sum string) error {
	if !strings.HasPrefix(url, "https://") {
		return errors.New("Only HTTPS download URLs are supported.")
	}
	if err := mkdirs(dirOf(destination)); err != nil {
		return err
	}
	return step("Downloading "+label+"...", func() error {
		res, err := httpClient.Get(url)
		if err != nil {
			return fmt.Errorf("Failed to download %s: %w", url, err)
		}
		defer res.Body.Close()
		if res.StatusCode >= 400 {
			return fmt.Errorf("Failed to download %s: %s", url, res.Status)
		}
		tmp := destination + ".partial"
		out, err := os.Create(tmp)
		if err != nil {
			return fmt.Errorf("Unable to write download to %s", tmp)
		}
		defer os.Remove(tmp)
		_, err = io.Copy(out, res.Body)
		if err = errors.Join(err, out.Close()); err != nil {
			return fmt.Errorf("Failed to download %s: %w", url, err)
		}
		if err := verify(tmp, sum, label); err != nil {
			return err
		}
		return os.Rename(tmp, destination)
	})
}

func downloadExecutable(url, destination, label string) error {
	if err := download(url, destination, label, ""); err != nil {
		return err
	}
	return os.Chmod(destination, 0o755)
}

func extractTarGz(archive, destination, label string) error {
	if err := mkdirs(destination); err != nil {
		return err
	}
	return step("Extracting "+label+"...", func() error {
		return runOrFail(defaultTimeout, "tar", "-xzf", archive, "-C", destination)
	})
}

// installFromTarball downloads and unpacks, returning the extracted root.
func installFromTarball(url, destination, label, sum string) (string, error) {
	if err := mkdirs(destination); err != nil {
		return "", err
	}
	archive := destination + "/" + path.Base(url)
	if !exists(archive) {
		if err := download(url, archive, label, sum); err != nil {
			return "", err
		}
	} else if err := verify(archive, sum, label); err != nil {
		return "", err
	}
	if err := extractTarGz(archive, destination, label); err != nil {
		return "", err
	}
	os.Remove(archive)
	entries, err := os.ReadDir(destination)
	if err == nil && len(entries) == 1 && entries[0].IsDir() {
		return destination + "/" + entries[0].Name(), nil
	}
	return destination, err
}

func compile(source, binary, output, label string) error {
	return step("Compiling "+label+" (this may take a few minutes)...", func() error {
		if err := runOrFail(15*time.Minute, "make", "-C", source); err != nil {
			return err
		}
		var built string
		filepath.WalkDir(source, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() && d.Name() == binary {
				built = p
				return filepath.SkipAll
			}
			return nil
		})
		if built == "" {
			return fmt.Errorf("Compiled binary [%s] was not found in %s.", binary, source)
		}
		data, err := os.ReadFile(built)
		if err != nil {
			return err
		}
		if err := mkdirs(dirOf(output)); err != nil {
			return err
		}
		return os.WriteFile(output, data, 0o755)
	})
}

// resolveBinary returns the cached binary, installing it on first use.
func resolveBinary(p Paths, service, file string, install func(path string) error) (string, error) {
	target := p.binary(service, file)
	if isExecutable(target) {
		return target, nil
	}
	if err := install(target); err != nil {
		return "", err
	}
	if isExecutable(target) {
		return target, nil
	}
	return "", fmt.Errorf("Unable to resolve binary for %s.", service)
}
