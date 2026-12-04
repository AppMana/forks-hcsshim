package cim

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf16"
)

// UnionFS tombstone kinds, as the filter writes them in its tombstone lists and
// in its summary of a session.
const (
	// unionTombstoneDeleted hides a path of the layers below a scratch.
	unionTombstoneDeleted = 2
	// unionTombstoneOpaque hides the contents the layers below a scratch have
	// in a directory that was deleted and created again in the scratch.
	unionTombstoneOpaque = 3
)

// A UnionTombstone is a path, relative to the container root, that a UnionFS
// scratch hides from the layers below it.
type UnionTombstone struct {
	Path string
	// Opaque is set for a directory the scratch holds again: the scratch's
	// directory shows, without the contents of the layers below.
	Opaque bool
}

func (t UnionTombstone) kind() uint16 {
	if t.Opaque {
		return unionTombstoneOpaque
	}
	return unionTombstoneDeleted
}

// parseUnionTombstones decodes a UnionFS tombstone list, which the filter
// writes for each session in the scratch volume's System Volume Information
// directory. Each entry is the offset of the next entry (0 for the last), the
// kind, the byte length of the UTF-16 path, eight reserved bytes, the path and
// four terminating zero bytes. Anything else is rejected rather than guessed at.
func parseUnionTombstones(b []byte) ([]UnionTombstone, error) {
	var ts []UnionTombstone
	for len(b) > 0 {
		if len(b) < 20 {
			return nil, fmt.Errorf("tombstone entry truncated to %d bytes", len(b))
		}
		next := binary.LittleEndian.Uint32(b[0:4])
		kind := binary.LittleEndian.Uint16(b[4:6])
		nameLen := int(binary.LittleEndian.Uint16(b[6:8]))
		size := 16 + nameLen + 4
		switch {
		case kind != unionTombstoneDeleted && kind != unionTombstoneOpaque:
			return nil, fmt.Errorf("unknown tombstone kind %d", kind)
		case binary.LittleEndian.Uint64(b[8:16]) != 0:
			return nil, errors.New("tombstone reserved bytes are set")
		case nameLen == 0 || nameLen%2 != 0:
			return nil, fmt.Errorf("invalid tombstone path length %d", nameLen)
		case next != 0 && int(next) != size, next == 0 && len(b) != size:
			return nil, fmt.Errorf("tombstone entry of %d bytes does not match its path length %d", len(b), nameLen)
		case binary.LittleEndian.Uint32(b[16+nameLen:size]) != 0:
			return nil, errors.New("tombstone path is not terminated")
		}
		u := make([]uint16, nameLen/2)
		for i := range u {
			u[i] = binary.LittleEndian.Uint16(b[16+2*i:])
		}
		p := string(utf16.Decode(u))
		if !validUnionPath(p) {
			return nil, fmt.Errorf("invalid tombstone path %q", p)
		}
		ts = append(ts, UnionTombstone{Path: p, Opaque: kind == unionTombstoneOpaque})
		b = b[size:]
	}
	return ts, nil
}

func validUnionPath(p string) bool {
	return p != "" && !strings.ContainsAny(p, "/:") && !strings.HasPrefix(p, `\`) && !strings.HasSuffix(p, `\`) &&
		!strings.Contains(p, `\\`) && p != "." && p != ".." && !strings.HasPrefix(p, `..\`) &&
		!strings.Contains(p, `\..\`) && !strings.HasSuffix(p, `\..`) && !strings.HasPrefix(p, `.\`) &&
		!strings.Contains(p, `\.\`) && !strings.HasSuffix(p, `\.`)
}

// scratchEntry reports whether a path exists in the scratch itself, and
// whether it is a directory there.
type scratchEntry func(path string) (exists, dir bool, err error)

// foldUnionTombstones combines the tombstone lists of a scratch's sessions,
// oldest first, into the paths the scratch hides now. The filter records a
// session's new deletions only, so a later list overrides an earlier one, and
// a deleted path the scratch holds again was created again later: a file then
// shows, and a directory hides the contents of the layers below.
func foldUnionTombstones(sessions [][]UnionTombstone, inScratch scratchEntry) ([]UnionTombstone, error) {
	latest := map[string]UnionTombstone{}
	for _, s := range sessions {
		for _, t := range s {
			latest[strings.ToLower(t.Path)] = t
		}
	}
	keys := make([]string, 0, len(latest))
	for k := range latest {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var ts []UnionTombstone
	for _, k := range keys {
		if hiddenByParent(k, latest) {
			continue
		}
		t := latest[k]
		exists, dir, err := inScratch(t.Path)
		if err != nil {
			return nil, err
		}
		switch {
		case exists && !dir:
			continue
		case exists && dir:
			t.Opaque = true
		default:
			t.Opaque = false
		}
		ts = append(ts, t)
	}
	return ts, nil
}

// hiddenByParent reports whether a parent of the path with key k is deleted
// outright, which hides the path already.
func hiddenByParent(k string, latest map[string]UnionTombstone) bool {
	for i := strings.LastIndexByte(k, '\\'); i > 0; i = strings.LastIndexByte(k[:i], '\\') {
		if t, ok := latest[k[:i]]; ok && !t.Opaque {
			return true
		}
	}
	return false
}
