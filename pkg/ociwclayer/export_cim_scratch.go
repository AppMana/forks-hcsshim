//go:build windows

package ociwclayer

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/Microsoft/go-winio/pkg/guid"
	"github.com/Microsoft/hcsshim/computestorage"
	hcsschema "github.com/Microsoft/hcsshim/internal/hcs/schema2"
	"github.com/Microsoft/hcsshim/internal/log"
	"github.com/Microsoft/hcsshim/internal/wclayer"
	cimlayer "github.com/Microsoft/hcsshim/internal/wclayer/cim"
	"github.com/Microsoft/hcsshim/pkg/cimfs"
)

const filesPath = "Files"

// ExportCimScratchToTar writes the changes in a process-isolated container
// scratch layer, whose parent layers are the forked layer CIM at topCimPath,
// as an OCI layer tar stream. The caller must hold SeBackupPrivilege.
//
// HcsExportLayer exports the scratch's files and registry hive deltas in the
// Windows container layer transport format, but it derives deletions the WCIFS
// way, from directory entries missing in the scratch. A UnionFS scratch keeps
// only changed entries in its directories and records deletions in its own
// tombstone lists, so the deletions are taken from those lists instead. They
// come first in the stream, so that a directory deleted and created again
// holds only what the scratch holds.
func ExportCimScratchToTar(ctx context.Context, w io.Writer, scratchPath, topCimPath string) (err error) {
	g, err := guid.NewV4()
	if err != nil {
		return err
	}
	volume, err := cimfs.Mount(topCimPath, g, 0)
	if err != nil {
		return err
	}
	defer func() {
		if uErr := cimfs.Unmount(volume); uErr != nil {
			log.G(ctx).WithError(uErr).Warn("unmount CIM after scratch export")
		}
	}()
	layerID, err := cimlayer.LayerID(volume)
	if err != nil {
		return err
	}

	if err := wclayer.ActivateLayer(ctx, scratchPath); err != nil {
		return err
	}
	defer func() {
		if dErr := wclayer.DeactivateLayer(ctx, scratchPath); dErr != nil && err == nil {
			err = dErr
		}
	}()
	mountPath, err := wclayer.GetLayerMountPath(ctx, scratchPath)
	if err != nil {
		return err
	}
	tombstones, err := cimlayer.ReadUnionTombstones(mountPath)
	if err != nil {
		return err
	}

	exportPath, err := os.MkdirTemp(scratchPath, "export-")
	if err != nil {
		return err
	}
	defer func() {
		if rErr := os.RemoveAll(exportPath); rErr != nil && err == nil {
			err = rErr
		}
	}()
	r := wclayer.NewExportedLayerReader(ctx, exportPath)
	defer func() {
		if cErr := r.Close(); cErr != nil && err == nil {
			err = cErr
		}
	}()
	layerData := computestorage.LayerData{
		SchemaVersion: computestorage.Version{Major: 2, Minor: 1},
		FilterType:    hcsschema.UnionFS,
		Layers:        []hcsschema.Layer{{Id: layerID, Path: filepath.Join(volume, "Files")}},
	}
	if err := computestorage.ExportLayer(ctx, mountPath, exportPath, layerData, computestorage.ExportLayerOptions{IsWritableLayer: true}); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(exportPath, filesPath, cimlayer.UnionStatePath)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := writeEmptyTombstones(filepath.Join(exportPath, "tombstones.txt")); err != nil {
		return err
	}
	t := tar.NewWriter(w)
	for _, ts := range tombstones {
		name := filepath.Join(filesPath, filepath.Dir(ts.Path), WhiteoutPrefix+filepath.Base(ts.Path))
		if err := t.WriteHeader(&tar.Header{Name: filepath.ToSlash(name)}); err != nil {
			return err
		}
	}
	if err := writeTarEntriesFromLayer(ctx, r, t); err != nil {
		return err
	}
	return t.Close()
}

// writeEmptyTombstones replaces the tombstones.txt HcsExportLayer derived.
func writeEmptyTombstones(path string) error {
	return os.WriteFile(path, []byte("\xef\xbb\xbfVersion 1.0\r\n"), 0o644)
}
