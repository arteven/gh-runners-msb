package cachedisk

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// eraseFree removes what deleted files left behind in a raw ext4 image: every
// job can read the whole disk, not only its files. It also gives the space back
// to the host. The microVM cannot do this, as its disks do not take discards.
//
// It punches a hole for every run of blocks that the block bitmaps call free,
// so the image must have been unmounted cleanly (see inspect). A job could
// write to the image, so nothing in it is used unchecked.
func eraseFree(path string) (err error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			err = fmt.Errorf("erase deleted files: %w", err)
		}
	}()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	sb := make([]byte, 1024)
	if _, err := f.ReadAt(sb, 1024); err != nil {
		return err
	}
	u16 := binary.LittleEndian.Uint16
	u32 := binary.LittleEndian.Uint32
	const (
		incompatMetaBG, incompat64bits = 0x10, 0x80
		roCompatBigalloc               = 0x200
		blockUninit                    = 0x2 // group flag: no block was ever used, so there is no bitmap
	)
	incompat, shift := u32(sb[0x60:]), u32(sb[0x18:])
	if u16(sb[0x38:]) != 0xEF53 || shift > 6 {
		return errors.New("not an ext4 image")
	}
	if incompat&incompatMetaBG != 0 || u32(sb[0x64:])&roCompatBigalloc != 0 {
		return errors.New("unsupported ext4 layout")
	}
	bs := int64(1024) << shift
	first, blocks, perGroup := int64(u32(sb[0x14:])), int64(u32(sb[0x4:])), int64(u32(sb[0x20:]))
	descSize := int64(32)
	if incompat&incompat64bits != 0 {
		blocks |= int64(u32(sb[0x150:])) << 32
		descSize = int64(u16(sb[0xFE:]))
	}
	if descSize < 32 || descSize > 1024 || (incompat&incompat64bits != 0 && descSize < 64) ||
		perGroup <= 0 || perGroup > bs*8 || first > 1 || blocks <= first || blocks > fi.Size()/bs {
		return errors.New("ext4 superblock is inconsistent")
	}
	groups := (blocks - first + perGroup - 1) / perGroup
	descs := make([]byte, groups*descSize)
	if _, err := f.ReadAt(descs, (first+1)*bs); err != nil {
		return err
	}
	bitmap := make([]byte, bs)
	for g := range groups {
		d := descs[g*descSize:][:descSize]
		if u16(d[0x12:])&blockUninit != 0 {
			continue
		}
		at, wantFree := int64(u32(d)), int64(u16(d[0xC:]))
		if descSize >= 64 {
			at |= int64(u32(d[0x20:])) << 32
			wantFree |= int64(u16(d[0x2C:])) << 16
		}
		if at <= first || at >= blocks {
			return errors.New("ext4 block bitmap is out of range")
		}
		if _, err := f.ReadAt(bitmap, at*bs); err != nil {
			return err
		}
		start := first + g*perGroup
		n := min(perGroup, blocks-start)
		free := int64(0)
		for i := int64(0); i < n; {
			from := i
			for i < n && bitmap[i/8]>>(i%8)&1 == 0 {
				i++
			}
			if i > from {
				free += i - from
				if err := erase(f, (start+from)*bs, (i-from)*bs); err != nil {
					return err
				}
			}
			for i < n && bitmap[i/8]>>(i%8)&1 != 0 {
				i++
			}
		}
		if free != wantFree {
			return errors.New("ext4 block bitmap is inconsistent")
		}
	}
	return nil
}

// erase makes a range of f read as zeros: as a hole, or, where the filesystem
// cannot do that, by writing zeros over the data in it.
func erase(f *os.File, off, n int64) error {
	if punchHole(f, off, n) == nil {
		return nil
	}
	return writeZeros(f, off, n)
}

func writeZeros(f *os.File, off, n int64) error {
	zeros := make([]byte, 1<<20)
	for end := off + n; off < end; {
		data, err := f.Seek(off, unix.SEEK_DATA)
		if errors.Is(err, syscall.ENXIO) || err == nil && data >= end {
			return nil // only holes are left
		}
		if err != nil {
			return err
		}
		hole, err := f.Seek(data, unix.SEEK_HOLE)
		if err != nil {
			return err
		}
		for off = data; off < min(hole, end); {
			m, err := f.WriteAt(zeros[:min(int64(len(zeros)), min(hole, end)-off)], off)
			if err != nil {
				return err
			}
			off += int64(m)
		}
	}
	return nil
}
