package review

import (
	"bytes"
	"errors"
	"strconv"
	"strings"
)

// ParseGitEntries decodes NUL-delimited ls-tree or staged ls-files output.
func ParseGitEntries(listing []byte, index bool) (map[string]File, error) {
	files := map[string]File{}
	for _, row := range bytes.Split(listing, []byte{0}) {
		if len(row) == 0 {
			continue
		}
		meta, path, ok := strings.Cut(string(row), "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 {
			return nil, errors.New("invalid Git entry")
		}
		mode, err := strconv.ParseUint(fields[0], 8, 32)
		if err != nil {
			return nil, err
		}
		oid := fields[2]
		if index {
			oid = fields[1]
			if fields[2] != "0" {
				return nil, errors.New("resolve index conflicts before review")
			}
		}
		kind := "regular"
		if mode == 0120000 {
			kind = "symlink"
		}
		if mode == 0160000 {
			kind = "submodule"
		}
		files[path] = File{Path: path, Kind: kind, Mode: uint32(mode) & 0777, OID: oid}
	}
	return files, nil
}

// GitFileMode is used only for Git comparisons, never local restore snapshots.
func GitFileMode(kind string, mode uint32) uint32 {
	if kind != "regular" {
		return 0
	}
	if mode&0100 != 0 {
		return 0755
	}
	return 0644
}
