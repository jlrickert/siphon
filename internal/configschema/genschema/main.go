// Command genschema writes the configuration's JSON schema to the file
// named by its argument. go generate runs it (internal/configschema).
package main

import (
	"fmt"
	"os"

	"github.com/jlrickert/siphon/internal/configschema"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: genschema FILE")
		os.Exit(2)
	}
	data, err := configschema.Generate()
	if err == nil {
		err = os.WriteFile(os.Args[1], data, 0o644) //nolint:gosec // a file of the repository
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "genschema:", err)
		os.Exit(1)
	}
}
