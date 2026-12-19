//go:build !linux

package main

import "github.com/spf13/cobra"

func registerWSLCommand(*cobra.Command, *string) {}
