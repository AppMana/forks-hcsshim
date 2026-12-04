//go:build windows

package cim

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"unsafe"

	"github.com/Microsoft/go-winio"
	"github.com/Microsoft/go-winio/pkg/guid"
	"golang.org/x/sys/windows"
)

const (
	// unionTombstoneListsPattern matches the tombstone lists UnionFS keeps in
	// a scratch volume, one per session.
	unionTombstoneListsPattern = `System Volume Information\*_Tombstones.bin`
	// UnionStatePath is the filter's record of a scratch's union, which it
	// reads when it attaches and rewrites when it detaches. It is union
	// metadata, not container content.
	UnionStatePath = `Windows\container_tombstones.json`
	// unionStateDir holds UnionStatePath. The filter writes the record only
	// if the scratch holds this directory.
	unionStateDir = `Windows`
	// sandboxHivesPath holds a scratch's registry hive deltas, which UnionFS
	// creates when it first attaches.
	sandboxHivesPath = `WcSandboxState\Hives`
	// unionPathNamespace is the path namespace UnionFS records for a process
	// isolated container scratch.
	unionPathNamespace = 2
)

// unionState is the content of UnionStatePath.
type unionState struct {
	UnionID         string   `json:"unionId"`
	PathNamespace   int      `json:"pathNamespace"`
	ScratchRootPath string   `json:"scratchRootPath"`
	LayerRootPaths  []string `json:"layerRootPaths"`
	TombstonePaths  [][]any  `json:"tombstonePaths,omitempty"`
}

// ReadUnionTombstones returns the paths the UnionFS scratch volume mounted at
// root hides from the layers below it, over all of its sessions.
func ReadUnionTombstones(root string) ([]UnionTombstone, error) {
	lists, err := filepath.Glob(filepath.Join(root, unionTombstoneListsPattern))
	if err != nil {
		return nil, err
	}
	created := make(map[string]int64, len(lists))
	for _, l := range lists {
		fi, err := os.Stat(l)
		if err != nil {
			return nil, err
		}
		created[l] = fi.Sys().(*syscall.Win32FileAttributeData).CreationTime.Nanoseconds()
	}
	sort.Slice(lists, func(i, j int) bool {
		if created[lists[i]] != created[lists[j]] {
			return created[lists[i]] < created[lists[j]]
		}
		return lists[i] < lists[j]
	})
	sessions := make([][]UnionTombstone, 0, len(lists))
	for _, l := range lists {
		b, err := os.ReadFile(l)
		if err != nil {
			return nil, err
		}
		ts, err := parseUnionTombstones(b)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", l, err)
		}
		sessions = append(sessions, ts)
	}
	return foldUnionTombstones(sessions, func(p string) (bool, bool, error) {
		fi, err := os.Lstat(filepath.Join(root, p))
		if errors.Is(err, os.ErrNotExist) {
			return false, false, nil
		} else if err != nil {
			return false, false, err
		}
		return true, fi.IsDir(), nil
	})
}

// kind is the tombstone kind the filter records for t.
func (t UnionTombstone) kind() uint16 {
	if t.Opaque {
		return unionTombstoneOpaque
	}
	return unionTombstoneDeleted
}

// WriteUnionState records, in the UnionFS scratch volume mounted at root,
// every path the scratch hides, so that the filter hides them again and opens
// the scratch's registry hive deltas the next time it attaches. The filter
// itself records only the paths deleted in its last session, and takes a
// scratch without a record for a new one, whose hive deltas it fails to
// create. layerVolume is the mounted layer CIM below the scratch.
func WriteUnionState(root, layerVolume string) error {
	if _, err := os.Stat(filepath.Join(root, sandboxHivesPath)); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	ts, err := ReadUnionTombstones(root)
	if err != nil {
		return err
	}
	s, err := readUnionState(root)
	if err != nil {
		return err
	}
	if s == nil {
		if s, err = newUnionState(layerVolume); err != nil {
			return err
		}
	}
	s.TombstonePaths = nil
	for _, t := range ts {
		s.TombstonePaths = append(s.TombstonePaths, []any{t.Path, t.kind()})
	}
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	dir := filepath.Join(root, unionStateDir)
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		if err := copyDirectory(filepath.Join(layerVolume, "Files", unionStateDir), dir); err != nil {
			return fmt.Errorf("create %s in scratch: %w", unionStateDir, err)
		}
	} else if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(root, UnionStatePath), b, 0o644)
}

// readUnionState returns the filter's record in the scratch volume mounted at
// root, or nil if there is none.
func readUnionState(root string) (*unionState, error) {
	b, err := os.ReadFile(filepath.Join(root, UnionStatePath))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var s unionState
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("%s: %w", UnionStatePath, err)
	}
	if s.UnionID == "" || s.PathNamespace != unionPathNamespace || s.ScratchRootPath == "" || len(s.LayerRootPaths) == 0 {
		return nil, fmt.Errorf("%s does not describe a process isolated container union", UnionStatePath)
	}
	return &s, nil
}

// newUnionState returns a record like the one the filter writes for a scratch
// over the mounted layer CIM layerVolume. The filter accepts a record whose
// union and scratch disk identifiers are not those of the current union.
func newUnionState(layerVolume string) (*unionState, error) {
	layerID, err := LayerID(layerVolume)
	if err != nil {
		return nil, err
	}
	g, err := guid.NewV4()
	if err != nil {
		return nil, err
	}
	return &unionState{
		UnionID:         g.String(),
		PathNamespace:   unionPathNamespace,
		ScratchRootPath: `\Device\VhdHardDisk{` + g.String() + `}\`,
		LayerRootPaths:  []string{`\Device\cimfs\` + layerID + `\Files`},
	}, nil
}

// copyDirectory creates the directory dst with the metadata of the directory
// src, the way UnionFS copies a directory of the layers below up into the
// scratch. Parts of the security descriptor src does not have are left as the
// file system assigns them.
func copyDirectory(src, dst string) error {
	e, err := readCimEntry(src)
	if err != nil {
		return err
	}
	if e.info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 || len(e.reparseData) != 0 {
		return fmt.Errorf("%s is not a plain directory", src)
	}
	var sd *windows.SECURITY_DESCRIPTOR
	var si windows.SECURITY_INFORMATION
	if len(e.securityDescriptor) != 0 {
		if si, err = securityInformation(e.securityDescriptor); err != nil {
			return fmt.Errorf("%s: %w", src, err)
		}
		sd = (*windows.SECURITY_DESCRIPTOR)(unsafe.Pointer(&e.securityDescriptor[0]))
	}
	if err := os.Mkdir(dst, 0o755); err != nil {
		return err
	}
	return winio.RunWithPrivileges([]string{winio.SeRestorePrivilege, winio.SeSecurityPrivilege}, func() error {
		f, err := winio.OpenForBackup(dst, windows.GENERIC_READ|windows.GENERIC_WRITE|windows.WRITE_DAC|windows.WRITE_OWNER|windows.ACCESS_SYSTEM_SECURITY, 0, windows.OPEN_EXISTING)
		if err != nil {
			return err
		}
		defer f.Close()
		if si != 0 {
			if err := windows.SetKernelObjectSecurity(windows.Handle(f.Fd()), si, sd); err != nil {
				return fmt.Errorf("set security of %s: %w", dst, err)
			}
		}
		if len(e.extendedAttributes) != 0 {
			bw := winio.NewBackupFileWriter(f, true)
			w := winio.NewBackupStreamWriter(bw)
			if err := w.WriteHeader(&winio.BackupHeader{Id: winio.BackupEaData, Size: int64(len(e.extendedAttributes))}); err != nil {
				return err
			}
			if _, err := w.Write(e.extendedAttributes); err != nil {
				return err
			}
			if err := bw.Close(); err != nil {
				return err
			}
		}
		return winio.SetFileBasicInfo(f, &e.info)
	})
}

// securityInformation returns the parts the self-relative security descriptor
// b holds.
func securityInformation(b []byte) (windows.SECURITY_INFORMATION, error) {
	if len(b) < 20 {
		return 0, errors.New("invalid security descriptor")
	}
	sd := (*windows.SECURITY_DESCRIPTOR)(unsafe.Pointer(&b[0]))
	if !sd.IsValid() || int(sd.Length()) > len(b) {
		return 0, errors.New("invalid security descriptor")
	}
	control, _, err := sd.Control()
	if err != nil {
		return 0, err
	}
	var si windows.SECURITY_INFORMATION
	if o, _, err := sd.Owner(); err != nil {
		return 0, err
	} else if o != nil {
		si |= windows.OWNER_SECURITY_INFORMATION
	}
	if g, _, err := sd.Group(); err != nil {
		return 0, err
	} else if g != nil {
		si |= windows.GROUP_SECURITY_INFORMATION
	}
	if control&windows.SE_DACL_PRESENT != 0 {
		si |= windows.DACL_SECURITY_INFORMATION
		if control&windows.SE_DACL_PROTECTED != 0 {
			si |= windows.PROTECTED_DACL_SECURITY_INFORMATION
		} else {
			si |= windows.UNPROTECTED_DACL_SECURITY_INFORMATION
		}
	}
	if control&windows.SE_SACL_PRESENT != 0 {
		si |= windows.SACL_SECURITY_INFORMATION
		if control&windows.SE_SACL_PROTECTED != 0 {
			si |= windows.PROTECTED_SACL_SECURITY_INFORMATION
		} else {
			si |= windows.UNPROTECTED_SACL_SECURITY_INFORMATION
		}
	}
	return si, nil
}
