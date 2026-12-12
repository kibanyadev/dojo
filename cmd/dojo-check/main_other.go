//go:build !linux

package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "dojo-check runs on Linux only")
	os.Exit(3)
}
