package cachedisk

import "golang.org/x/sys/unix"

func reflink(src, dst string) error { return unix.Clonefile(src, dst, 0) }
