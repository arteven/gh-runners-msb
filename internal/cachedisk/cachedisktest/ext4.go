// Package cachedisktest fakes cache disks for tests.
package cachedisktest

import (
	"encoding/binary"
	"os"
	"testing"
)

// SizeMiB is the size of the image that WriteExt4 describes.
const SizeMiB = 64

// WriteExt4 writes to the file at path what the host reads of an ext4 image with
// used MiB in use: the superblock, one group and its bitmap. dirty is a disk
// whose VM died with it mounted.
func WriteExt4(t testing.TB, path string, used int64, dirty bool) {
	t.Helper()
	const block, perMiB = 4096, 256
	le := binary.LittleEndian
	b := make([]byte, 3*block)
	sb, group, bitmap := b[1024:], b[block:], b[2*block:]
	free := uint32((SizeMiB - used) * perMiB)
	le.PutUint32(sb[0x4:], SizeMiB*perMiB)
	le.PutUint32(sb[0xC:], free)
	le.PutUint32(sb[0x18:], 2) // 4 KiB blocks
	le.PutUint32(sb[0x20:], 8*block)
	le.PutUint16(sb[0x38:], 0xEF53)
	le.PutUint16(sb[0x3A:], 1)
	if dirty {
		le.PutUint32(sb[0x60:], 0x4)
	}
	le.PutUint32(group, 2)
	le.PutUint16(group[0xC:], uint16(free))
	for i := range used * perMiB / 8 {
		bitmap[i] = 0xFF
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt(b, 0); err != nil {
		t.Fatal(err)
	}
}
