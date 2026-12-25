package cachedisk

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
)

// Usage is what the superblock of an ext4 image says about it.
type Usage struct{ Used, Size int64 }

// inspect reads the superblock of a raw ext4 image from the host. It fails
// unless the filesystem was unmounted cleanly, so a disk whose VM died with it
// mounted is never saved. Reading it here also means the guest's word is not
// needed for how full the disk is. It does not prove that the guest finished
// preparing the disk: a VM that shuts down unmounts it cleanly by itself.
func inspect(path string) (Usage, error) {
	f, err := os.Open(path)
	if err != nil {
		return Usage{}, err
	}
	defer f.Close()
	sb := make([]byte, 1024)
	if _, err := io.ReadFull(io.NewSectionReader(f, 1024, 1024), sb); err != nil {
		return Usage{}, fmt.Errorf("read ext4 superblock: %w", err)
	}
	u16 := binary.LittleEndian.Uint16
	u32 := binary.LittleEndian.Uint32
	if u16(sb[0x38:]) != 0xEF53 {
		return Usage{}, errors.New("not an ext4 image")
	}
	const (
		stateClean, stateErrors         = 1, 2
		incompatRecover, incompat64bits = 0x4, 0x80
	)
	incompat := u32(sb[0x60:])
	if state := u16(sb[0x3A:]); state&stateClean == 0 || state&stateErrors != 0 || incompat&incompatRecover != 0 {
		return Usage{}, errors.New("disk was not unmounted cleanly")
	}
	blocks, free := uint64(u32(sb[0x4:])), uint64(u32(sb[0xC:]))
	if incompat&incompat64bits != 0 {
		blocks |= uint64(u32(sb[0x150:])) << 32
		free |= uint64(u32(sb[0x158:])) << 32
	}
	shift := u32(sb[0x18:])
	fi, err := f.Stat()
	if err != nil {
		return Usage{}, err
	}
	// The image was writable to a job, so its numbers are checked, not trusted.
	if shift > 6 || free > blocks || blocks > uint64(fi.Size())>>(10+shift) {
		return Usage{}, errors.New("ext4 superblock is inconsistent")
	}
	return Usage{Used: int64((blocks - free) << (10 + shift)), Size: int64(blocks << (10 + shift))}, nil
}
