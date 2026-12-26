// testshard runs one shard of a go test command (internal/testshard).
package main

import (
	"fmt"
	"os"

	"github.com/zachlatta/intelligence/internal/testshard"
)

func main() {
	if err := testshard.Main(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "testshard:", err)
		os.Exit(1)
	}
}
