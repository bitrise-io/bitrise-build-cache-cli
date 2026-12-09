package buildanalyzer

import (
	"encoding/binary"
	"time"
)

// fileInfo is llbuild's stat of an input file; Xcode leaves its device, inode and checksum zero.
type fileInfo struct {
	Mode    uint64
	Size    uint64
	ModTime time.Time
}

// An ExistingInput value is llbuild's BuildValue kind byte, a uint32 count of FileInfos (one), and
// the FileInfo: device, inode, mode, size, mtime seconds and nanoseconds as uint64s, then a 32-byte
// checksum; little-endian (BuildValue.h, FileInfo.h). A MissingInput value is its kind byte alone.
const (
	valueKindExistingInput = 2
	valueKindMissingInput  = 3
	existingInputValueLen  = 1 + 4 + 6*8 + 32
)

// decodeFileInfo returns the stat an ExistingInput value holds, nil for any other value.
func decodeFileInfo(value []byte) *fileInfo {
	if len(value) != existingInputValueLen || value[0] != valueKindExistingInput || binary.LittleEndian.Uint32(value[1:5]) != 1 {
		return nil
	}

	field := func(i int) uint64 { return binary.LittleEndian.Uint64(value[5+8*i:]) }

	return &fileInfo{
		Mode:    field(2),
		Size:    field(3),
		ModTime: time.Unix(int64(field(4)), int64(field(5))).UTC(), //nolint:gosec // a Unix time and its nanoseconds
	}
}

func isMissingInput(value []byte) bool {
	return len(value) == 1 && value[0] == valueKindMissingInput
}
