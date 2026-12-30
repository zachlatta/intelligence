package main

import (
	"fmt"
	"os"

	"github.com/zachlatta/intelligence/internal/testgate"
)

func main() {
	args := os.Args[1:]
	if len(args) > 0 {
		switch args[0] {
		case "-affected", "--affected":
			if err := testgate.RunAffected(args[1:]); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			return
		case "-list-affected", "--list-affected":
			pkgs, err := testgate.ListAffected()
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			for _, p := range pkgs {
				fmt.Println(p)
			}
			return
		}
	}
	if err := testgate.Run(args); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
