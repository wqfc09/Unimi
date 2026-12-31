package sshfs

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

const backend = "FUSE"
const backendOptions = ""

func unmountTool() (string, error) {
	if err := unix.Access("/dev/fuse", unix.R_OK|unix.W_OK); err != nil {
		return "", fmt.Errorf("/dev/fuse 不可用: %w", err)
	}
	for _, name := range []string{"fusermount3", "fusermount"} {
		if path, err := exec.LookPath(name); err == nil {
			return path, nil
		}
	}
	return "", errors.New("找不到 fusermount3 或 fusermount")
}

func mounted(point string) (volume, error) {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return volume{}, err
	}
	return parseMounts(string(data), point)
}

func parseMounts(data, point string) (volume, error) {
	escape := strings.NewReplacer("\\", "\\134", " ", "\\040", "\t", "\\011", "\n", "\\012")
	name := escape.Replace(point)
	var found volume
	for line := range strings.SplitSeq(data, "\n") {
		if line == "" {
			continue
		}
		left, right, ok := strings.Cut(line, " - ")
		fields, fs := strings.Fields(left), strings.Fields(right)
		if !ok || len(fields) < 6 || len(fs) < 3 {
			return volume{}, errors.New("挂载表格式异常")
		}
		if fields[4] != name {
			continue
		}
		if found.id != "" {
			return volume{}, errors.New("同一路径存在多层挂载")
		}
		opts := strings.Split(fields[5], ",")
		safe := fs[0] == "fuse.sshfs"
		for _, o := range []string{"ro", "nosuid", "nodev", "noexec"} {
			safe = safe && slices.Contains(opts, o)
		}
		found = volume{id: fields[0], source: fs[1], safe: safe}
	}
	return found, nil
}
