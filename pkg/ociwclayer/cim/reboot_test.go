//go:build windows

package cim

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/Microsoft/go-winio"
	"github.com/Microsoft/go-winio/vhd"
	"golang.org/x/sys/windows"

	"github.com/Microsoft/hcsshim/computestorage"
	hcsschema "github.com/Microsoft/hcsshim/internal/hcs/schema2"
	"github.com/Microsoft/hcsshim/internal/wclayer"
	"github.com/Microsoft/hcsshim/pkg/cimfs"
)

// A restart of the host takes down every CIM volume, activated scratch and
// UnionFS filter while the records on the mount targets stay. Unmount must
// then clear the record instead of failing on the volumes that are gone.
func TestCimUnmountAfterVolumesAreGone(t *testing.T) {
	if !cimfs.IsCimFSSupported() {
		t.Skip("CimFS is not supported on this host")
	}
	ctx := context.Background()
	root := t.TempDir()
	cimDir := filepath.Join(root, "cim-layers")
	if err := os.MkdirAll(cimDir, 0o755); err != nil {
		t.Fatal(err)
	}
	w, err := cimfs.Create(cimDir, "", "base.cim")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{`Files`, `Files\Windows`} {
		if err := w.AddFile(d, &winio.FileBasicInfo{FileAttributes: windows.FILE_ATTRIBUTE_DIRECTORY}, 0, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	baseCim := filepath.Join(cimDir, "base.cim")
	t.Cleanup(func() { _ = cimfs.DestroyCim(ctx, baseCim) })

	scratch := filepath.Join(root, "scratch")
	if err := os.MkdirAll(scratch, 0o755); err != nil {
		t.Fatal(err)
	}
	h, err := vhd.CreateVirtualDisk(filepath.Join(scratch, "sandbox.vhdx"), vhd.VirtualDiskAccessNone, vhd.CreateVirtualDiskFlagNone, &vhd.CreateVirtualDiskParameters{
		Version:  2,
		Version2: vhd.CreateVersion2{MaximumSize: 1 << 30, BlockSizeInBytes: 1 << 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	err = computestorage.FormatWritableLayerVhd(ctx, windows.Handle(h))
	windows.CloseHandle(windows.Handle(h)) //nolint:errcheck
	if err != nil {
		t.Fatal(err)
	}

	for name, mount := range map[string]func(target string) (string, error){
		"read-only": func(target string) (string, error) { return MountReadOnly(ctx, baseCim, target) },
		"scratch":   func(target string) (string, error) { return MountScratch(ctx, scratch, baseCim, target) },
	} {
		t.Run(name, func(t *testing.T) {
			target := filepath.Join(root, "mount-"+name)
			mounted, err := mount(target)
			if err != nil {
				t.Fatal(err)
			}
			r, err := readRecord(target)
			if err != nil {
				t.Fatal(err)
			}
			if r.Scratch != "" {
				if err := computestorage.DetachOverlayFilter(ctx, r.ScratchMount, hcsschema.UnionFS); err != nil {
					t.Fatal(err)
				}
				if err := wclayer.DeactivateLayer(ctx, r.Scratch); err != nil {
					t.Fatal(err)
				}
			}
			if err := cimfs.Unmount(r.Volume); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(mounted); err == nil {
				t.Fatalf("%s is reachable after its volumes went", mounted)
			}

			if err := Unmount(ctx, target); err != nil {
				t.Fatalf("Unmount after the volumes went: %v", err)
			}
			if _, err := Root(target); !errors.Is(err, ErrNotCimMount) {
				t.Errorf("Root after Unmount: %v, want ErrNotCimMount", err)
			}
			if err := os.Remove(target); err != nil {
				t.Errorf("remove the target: %v", err)
			}
		})
	}
}
