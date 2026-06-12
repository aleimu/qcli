// qcli binary entry point. All real work lives in internal/cli; this
// file is just a 5-line shim that forwards to cli.Run. See root.go
// for the orchestration and chat.go for -chat mode.
package main

import (
	"os"

	"github.com/example/qcli/internal/cli"
)

func main() {
	os.Exit(cli.Run(os.Args[1:]))
}
