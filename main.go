// Command stackd manages local databases and services on macOS.
package main

import (
	"os"

	"github.com/vblinden/stackd/internal/stackd"
)

// version is set at build time with -ldflags "-X main.version=v1.2.3".
var version = "dev"

func main() {
	app := stackd.NewApp()
	app.Version = version
	os.Exit(app.Run(os.Args[1:]))
}
