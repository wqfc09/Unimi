package main

import (
	"fmt"
	"os"

	"github.com/wqfc09/unimi/plugins/sandbox"
)

func main() {
	if err := sandbox.RunLinuxSupervisor(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
