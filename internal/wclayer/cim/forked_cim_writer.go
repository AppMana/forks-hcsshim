//go:build windows

package cim

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Microsoft/go-winio"
	"github.com/Microsoft/go-winio/pkg/guid"
	"golang.org/x/sys/windows"

	"github.com/Microsoft/hcsshim/internal/log"
	"github.com/Microsoft/hcsshim/pkg/cimfs"
)

// A ForkedCimLayerWriter implements the wclayer.LayerWriter interface to allow writing container
// image layers in the cim format.
// A cim layer consist of cim files (which are usually stored in the `cim-layers` directory and
// some other files which are stored in the directory of that layer (i.e the `path` directory).
type ForkedCimLayerWriter struct {
	*cimLayerWriter
	parentCimPath string
	// removed holds the paths this layer removed and did not add again.
	removed map[string]struct{}
	// removedFrom holds the directories this layer removed entries from.
	removedFrom map[string]string
	// dirs holds the metadata of the directories this layer added.
	dirs map[string]cimEntry
}

// cimEntry is the metadata of a file or directory in a CIM.
type cimEntry struct {
	info               winio.FileBasicInfo
	securityDescriptor []byte
	extendedAttributes []byte
	reparseData        []byte
}

func pathKey(p string) string {
	return strings.ToLower(filepath.Clean(p))
}

var _ CIMLayerWriter = &ForkedCimLayerWriter{}

func NewForkedCimLayerWriter(ctx context.Context, layerPath, cimPath string, parentLayerPaths, parentLayerCimPaths []string) (_ *ForkedCimLayerWriter, err error) {
	if !cimfs.IsCimFSSupported() {
		return nil, fmt.Errorf("CimFs not supported on this build")
	}

	parentCim := ""
	if len(parentLayerPaths) > 0 {
		// We only need to provide parent CIM name, it is assumed that both parent CIM
		// and newly created CIM are present in the same directory.
		parentCim = filepath.Base(parentLayerCimPaths[0])
	}

	cim, err := cimfs.Create(filepath.Dir(cimPath), parentCim, filepath.Base(cimPath))
	if err != nil {
		return nil, fmt.Errorf("error in creating a new cim: %w", err)
	}
	defer func() {
		if err != nil {
			cErr := cim.Close()
			if cErr != nil {
				log.G(ctx).WithError(err).Warnf("failed to close cim after error: %s", cErr)
			}
			cErr = cimfs.DestroyCim(ctx, cimPath)
			if cErr != nil {
				log.G(ctx).WithError(err).Warnf("failed to cleanup cim after error: %s", cErr)
			}
		}
	}()

	sfw, err := newStdFileWriter(layerPath, parentLayerPaths)
	if err != nil {
		return nil, fmt.Errorf("error in creating new standard file writer: %w", err)
	}
	parentCimPath := ""
	if len(parentLayerCimPaths) > 0 {
		parentCimPath = parentLayerCimPaths[0]
	}
	return &ForkedCimLayerWriter{
		parentCimPath: parentCimPath,
		removed:       map[string]struct{}{},
		removedFrom:   map[string]string{},
		dirs:          map[string]cimEntry{},
		cimLayerWriter: &cimLayerWriter{
			parentLayerPaths: parentLayerPaths,
			ctx:              ctx,
			cimWriter:        cim,
			stdFileWriter:    sfw,
			layerPath:        layerPath,
		},
	}, nil
}

// Add adds a file to the layer with given metadata.
func (cw *ForkedCimLayerWriter) Add(name string, fileInfo *winio.FileBasicInfo, fileSize int64, securityDescriptor []byte, extendedAttributes []byte, reparseData []byte) error {
	if err := cw.cimLayerWriter.Add(name, fileInfo, fileSize, securityDescriptor, extendedAttributes, reparseData); err != nil {
		return err
	}
	key := pathKey(name)
	delete(cw.removed, key)
	if fileInfo.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		cw.dirs[key] = cimEntry{
			info:               *fileInfo,
			securityDescriptor: append([]byte(nil), securityDescriptor...),
			extendedAttributes: append([]byte(nil), extendedAttributes...),
			reparseData:        append([]byte(nil), reparseData...),
		}
	} else {
		delete(cw.dirs, key)
	}
	return nil
}

// Remove removes a file or directory that was present in a parent layer from
// the layer.
//
// A forked CIM deletes only files, so the path is first replaced with an empty
// file, which drops a directory together with its contents.
func (cw *ForkedCimLayerWriter) Remove(name string) error {
	// set active write to nil so that we panic if layer tar is incorrectly formatted.
	cw.activeWriter = nil
	err := cw.cimWriter.AddFile(name, &winio.FileBasicInfo{FileAttributes: windows.FILE_ATTRIBUTE_NORMAL}, 0, nil, nil, nil)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("failed to remove file: %w", err)
	}
	if err := cw.cimWriter.Unlink(name); err != nil {
		return fmt.Errorf("failed to remove file: %w", err)
	}
	key := pathKey(name)
	cw.removed[key] = struct{}{}
	delete(cw.dirs, key)
	if parent := filepath.Dir(filepath.Clean(name)); parent != "." {
		cw.removedFrom[pathKey(parent)] = parent
	}
	return nil
}

// Close finishes the layer writing process and releases any resources.
func (cw *ForkedCimLayerWriter) Close(ctx context.Context) error {
	err := cw.restoreDirectories(ctx)
	if cErr := cw.cimLayerWriter.Close(ctx); err == nil {
		err = cErr
	}
	return err
}

// restoreDirectories adds again, with their metadata, the directories the layer
// removed entries from. A forked CIM directory left with no entries of its own
// shows its parent's entries again unless it is added after its last removal.
func (cw *ForkedCimLayerWriter) restoreDirectories(ctx context.Context) (err error) {
	var dirs []string
	for _, d := range cw.removedFrom {
		if !cw.isRemoved(d) {
			dirs = append(dirs, d)
		}
	}
	sort.Strings(dirs)
	volume := ""
	defer func() {
		if volume != "" {
			if uErr := cimfs.Unmount(volume); uErr != nil {
				log.G(ctx).WithError(uErr).Warn("unmount parent CIM")
			}
		}
	}()
	for _, d := range dirs {
		e, ok := cw.dirs[pathKey(d)]
		if !ok {
			if volume == "" {
				if cw.parentCimPath == "" {
					return fmt.Errorf("restore directory %s: no parent layer", d)
				}
				g, err := guid.NewV4()
				if err != nil {
					return err
				}
				if volume, err = cimfs.Mount(cw.parentCimPath, g, 0); err != nil {
					return fmt.Errorf("mount parent CIM %s: %w", cw.parentCimPath, err)
				}
			}
			if e, err = readCimEntry(filepath.Join(volume, d)); err != nil {
				return fmt.Errorf("restore directory %s: %w", d, err)
			}
		}
		if err := cw.cimWriter.AddFile(d, &e.info, 0, e.securityDescriptor, e.extendedAttributes, e.reparseData); err != nil {
			return fmt.Errorf("restore directory %s: %w", d, err)
		}
	}
	return nil
}

// isRemoved reports whether the layer removed p or one of its parents.
func (cw *ForkedCimLayerWriter) isRemoved(p string) bool {
	for p = filepath.Clean(p); p != "." && p != string(filepath.Separator); p = filepath.Dir(p) {
		if _, ok := cw.removed[pathKey(p)]; ok {
			return true
		}
	}
	return false
}

// readCimEntry reads the metadata of a file or directory in a mounted CIM.
func readCimEntry(path string) (e cimEntry, err error) {
	err = winio.RunWithPrivileges([]string{winio.SeBackupPrivilege, winio.SeSecurityPrivilege}, func() error {
		f, err := winio.OpenForBackup(path, windows.GENERIC_READ|winio.ACCESS_SYSTEM_SECURITY, windows.FILE_SHARE_READ, windows.OPEN_EXISTING)
		if err != nil {
			return err
		}
		defer f.Close()
		info, err := winio.GetFileBasicInfo(f)
		if err != nil {
			return err
		}
		e.info = *info
		br := winio.NewBackupFileReader(f, true)
		defer br.Close()
		r := winio.NewBackupStreamReader(br)
		for {
			hdr, err := r.Next()
			if errors.Is(err, io.EOF) {
				return nil
			} else if err != nil {
				return err
			}
			var dst *[]byte
			switch hdr.Id {
			case winio.BackupSecurity:
				dst = &e.securityDescriptor
			case winio.BackupEaData:
				dst = &e.extendedAttributes
			case winio.BackupReparseData:
				dst = &e.reparseData
			default:
				continue
			}
			if *dst, err = io.ReadAll(r); err != nil {
				return err
			}
		}
	})
	return e, err
}
