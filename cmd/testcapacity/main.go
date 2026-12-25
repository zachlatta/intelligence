// testcapacity runs one test suite under this host's test capacity (internal/testcapacity).
package main

import (
	"os"

	"github.com/zachlatta/intelligence/internal/testcapacity"
)

func main() { os.Exit(testcapacity.Main(os.Args[1:], os.Getenv, os.Stderr)) }
