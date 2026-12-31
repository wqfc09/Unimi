//go:build !linux && !darwin

package view

import "os"

func clone(*os.File, string) string { return "" }
