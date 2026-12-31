package sshfs

import (
	"strings"
	"testing"
)

func TestMountInfo(t *testing.T) {
	const line = "31 20 0:41 / /tmp/my\\040mount ro,nosuid,nodev,noexec,relatime shared:1 - fuse.sshfs unimifs-test rw,user_id=1000\n"
	const point = "/tmp/my mount"
	v, err := parseMounts(line, point)
	if err != nil || v != (volume{id: "31", source: "unimifs-test", safe: true}) {
		t.Fatal(v, err)
	}
	if v, err := parseMounts(strings.Replace(line, "ro,", "rw,", 1), point); err != nil || v.safe {
		t.Fatal("可写卷", v, err)
	}
	if _, err := parseMounts(line+line, point); err == nil {
		t.Fatal("重复挂载")
	}
}
