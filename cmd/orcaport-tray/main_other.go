//go:build !windows

package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "orcaport-tray は Windows 専用です。orcaport serve を使ってください")
	os.Exit(1)
}
