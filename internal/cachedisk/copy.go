package cachedisk

import (
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Copy says how a Runner's private copy was made. Its speed is one of the
// things to watch while --cache is experimental.
type Copy struct {
	Method   string // "reflink" or "sparse copy"
	Bytes    int64  // blocks the source occupies on the host
	Duration time.Duration
}

func (c Copy) String() string {
	return fmt.Sprintf("%s of %d MiB in %s", c.Method, c.Bytes>>20, c.Duration.Round(time.Millisecond))
}

// copyImage makes dst a private copy of src: a copy-on-write clone where the
// filesystem can do it (APFS, Btrfs, XFS with reflinks), else a copy of the
// data only, leaving holes as holes. dst must not exist.
func copyImage(src, dst string) (c Copy, err error) {
	start := time.Now()
	defer func() {
		c.Duration = time.Since(start)
		if err != nil {
			os.Remove(dst)
		}
	}()
	fi, err := os.Stat(src)
	if err != nil {
		return c, err
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		c.Bytes = st.Blocks * 512
	}
	c.Method = "reflink"
	if err := reflink(src, dst); err == nil {
		return c, nil
	}
	os.Remove(dst) // what a failed clone may have left
	c.Method = "sparse copy"
	return c, sparseCopy(src, dst, fi.Size())
}

func sparseCopy(src, dst string, size int64) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := out.Close(); err == nil {
			err = cerr
		}
	}()
	if err := out.Truncate(size); err != nil {
		return err
	}
	for off := int64(0); off < size; {
		data, err := in.Seek(off, unix.SEEK_DATA)
		if errors.Is(err, syscall.ENXIO) {
			return nil // only a hole is left
		}
		if err != nil {
			return fmt.Errorf("find data in %s: %w", src, err)
		}
		hole, err := in.Seek(data, unix.SEEK_HOLE)
		if err != nil {
			return fmt.Errorf("find hole in %s: %w", src, err)
		}
		if _, err := in.Seek(data, io.SeekStart); err != nil {
			return err
		}
		if _, err := out.Seek(data, io.SeekStart); err != nil {
			return err
		}
		if _, err := io.CopyN(out, in, hole-data); err != nil {
			return err
		}
		off = hole
	}
	return nil
}
