package main

import (
	"fmt"
	"os"

	"github.com/zachlatta/intelligence/internal/testgate"
)

func main() {
	if len(os.Args) < 2 || (os.Args[1] != "host" && os.Args[1] != "suite") {
		fmt.Fprintln(os.Stderr, "usage: testgate host|suite [go test flags...]")
		os.Exit(2)
	}
	if err := testgate.Run(os.Args[1], os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
