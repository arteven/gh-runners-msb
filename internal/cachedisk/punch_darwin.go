package cachedisk

import (
	"os"

	"golang.org/x/sys/unix"
)

// F_PUNCHHOLE takes an fpunchhole_t, whose fields are the first ones of Fstore_t.
func punchHole(f *os.File, off, n int64) error {
	return unix.FcntlFstore(f.Fd(), unix.F_PUNCHHOLE, &unix.Fstore_t{Offset: off, Length: n})
}
