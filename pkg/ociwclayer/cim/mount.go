//go:build windows

package cim

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/Microsoft/go-winio/pkg/bindfilter"
	"github.com/Microsoft/go-winio/pkg/guid"
	"github.com/Microsoft/hcsshim/computestorage"
	hcsschema "github.com/Microsoft/hcsshim/internal/hcs/schema2"
	"github.com/Microsoft/hcsshim/internal/log"
	"github.com/Microsoft/hcsshim/internal/wclayer"
	cimlayer "github.com/Microsoft/hcsshim/internal/wclayer/cim"
	"github.com/Microsoft/hcsshim/pkg/cimfs"
)

// mountStreamName is the alternate data stream on a mount target that records
// what MountScratch or MountReadOnly attached, so Unmount can undo it.
const mountStreamName = "hcsshim.cim-mount"

type mountRecord struct {
	Volume       string `json:"volume"`
	Scratch      string `json:"scratch,omitempty"`
	ScratchMount string `json:"scratchMount,omitempty"`
}

// ErrNotCimMount is returned by Unmount for a target that MountScratch or
// MountReadOnly did not mount.
var ErrNotCimMount = errors.New("not a CIM layer mount")

// MountScratch mounts a process-isolated container root at target, the way the
// runhcs shim mounts one for a container: the forked layer CIM at topCimPath,
// the scratch layer in scratchPath activated, and UnionFS merging the scratch
// over the CIM contents.
//
// UnionFS records only the paths deleted in its last session on a scratch, and
// fails to attach again to a scratch without that record. MountScratch and
// Unmount record every path the scratch hides, so that the scratch can be
// mounted again, by MountScratch or for a container.
func MountScratch(ctx context.Context, scratchPath, topCimPath, target string) (err error) {
	cleanup := []func() error{}
	defer func() {
		if err != nil {
			for i := len(cleanup) - 1; i >= 0; i-- {
				if cErr := cleanup[i](); cErr != nil {
					log.G(ctx).WithError(cErr).Warn("undo CIM scratch mount")
				}
			}
		}
	}()

	volume, err := mountCim(topCimPath)
	if err != nil {
		return err
	}
	cleanup = append(cleanup, func() error { return cimfs.Unmount(volume) })

	if err := wclayer.ActivateLayer(ctx, scratchPath); err != nil {
		return err
	}
	cleanup = append(cleanup, func() error { return wclayer.DeactivateLayer(ctx, scratchPath) })

	mountPath, err := wclayer.GetLayerMountPath(ctx, scratchPath)
	if err != nil {
		return err
	}
	if err := cimlayer.WriteUnionState(mountPath, volume); err != nil {
		return err
	}
	layerData, err := unionLayerData(volume)
	if err != nil {
		return err
	}
	if err := computestorage.AttachOverlayFilter(ctx, mountPath, layerData); err != nil {
		return err
	}
	cleanup = append(cleanup, func() error { return computestorage.DetachOverlayFilter(ctx, mountPath, hcsschema.UnionFS) })

	return bind(target, mountPath, false, mountRecord{Volume: volume, Scratch: scratchPath, ScratchMount: mountPath}, &cleanup)
}

// MountReadOnly mounts the contents of the forked layer CIM at cimPath, which
// hold the merged view of the layer and all of its parents, read-only at target.
func MountReadOnly(ctx context.Context, cimPath, target string) (err error) {
	cleanup := []func() error{}
	defer func() {
		if err != nil {
			for i := len(cleanup) - 1; i >= 0; i-- {
				if cErr := cleanup[i](); cErr != nil {
					log.G(ctx).WithError(cErr).Warn("undo CIM read-only mount")
				}
			}
		}
	}()

	volume, err := mountCim(cimPath)
	if err != nil {
		return err
	}
	cleanup = append(cleanup, func() error { return cimfs.Unmount(volume) })
	return bind(target, filepath.Join(volume, "Files"), true, mountRecord{Volume: volume}, &cleanup)
}

// Unmount undoes MountScratch or MountReadOnly at target.
func Unmount(ctx context.Context, target string) error {
	target = filepath.Clean(target)
	b, err := os.ReadFile(target + ":" + mountStreamName)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%s: %w", target, ErrNotCimMount)
	} else if err != nil {
		return err
	}
	var r mountRecord
	if err := json.Unmarshal(b, &r); err != nil {
		return fmt.Errorf("%s: mount record: %w", target, err)
	}
	if err := bindfilter.RemoveFileBinding(target); err != nil {
		return fmt.Errorf("remove binding %s: %w", target, err)
	}
	if r.Scratch != "" {
		if err := computestorage.DetachOverlayFilter(ctx, r.ScratchMount, hcsschema.UnionFS); err != nil {
			return err
		}
		if err := cimlayer.WriteUnionState(r.ScratchMount, r.Volume); err != nil {
			return err
		}
		if err := wclayer.DeactivateLayer(ctx, r.Scratch); err != nil {
			return err
		}
	}
	if err := cimfs.Unmount(r.Volume); err != nil {
		return err
	}
	return os.Remove(target + ":" + mountStreamName)
}

func mountCim(cimPath string) (string, error) {
	g, err := guid.NewV4()
	if err != nil {
		return "", err
	}
	return cimfs.Mount(cimPath, g, 0)
}

// unionLayerData describes the mounted CIM volume as the UnionFS parent of a
// scratch layer. Container contents are under the CIM's Files directory.
func unionLayerData(volume string) (computestorage.LayerData, error) {
	id, err := cimlayer.LayerID(volume)
	if err != nil {
		return computestorage.LayerData{}, err
	}
	return computestorage.LayerData{
		FilterType: hcsschema.UnionFS,
		Layers:     []hcsschema.Layer{{Id: id, Path: filepath.Join(volume, "Files")}},
	}, nil
}

func bind(target, source string, readOnly bool, r mountRecord, cleanup *[]func() error) error {
	target = filepath.Clean(target)
	if err := bindfilter.ApplyFileBinding(target, source, readOnly); err != nil {
		return fmt.Errorf("bind %s to %s: %w", target, source, err)
	}
	*cleanup = append(*cleanup, func() error { return bindfilter.RemoveFileBinding(target) })
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return os.WriteFile(target+":"+mountStreamName, b, 0o600)
}
