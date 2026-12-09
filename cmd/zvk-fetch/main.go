// Command zvk-fetch is the `zvk fetch` implementation as a separate binary, so
// that its heavy TLS-fingerprinting dependencies are only downloaded and built
// for users who run `zvk fetch` (zvk builds it on first use).
package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/zoptia/zvk/internal/fetch"
)

func main() {
	if err := fetch.Run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "zvk: %v\n", err)
		var uerr *fetch.UsageError
		if errors.As(err, &uerr) {
			os.Exit(2)
		}
		os.Exit(1)
	}
}
