//go:build windows

package cim_test

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Microsoft/go-winio"
	"github.com/Microsoft/go-winio/pkg/guid"
	"github.com/Microsoft/go-winio/vhd"
	"golang.org/x/sys/windows"

	"github.com/Microsoft/hcsshim/computestorage"
	hcsschema "github.com/Microsoft/hcsshim/internal/hcs/schema2"
	"github.com/Microsoft/hcsshim/internal/wclayer"
	"github.com/Microsoft/hcsshim/internal/winapi"
	"github.com/Microsoft/hcsshim/pkg/cimfs"
	"github.com/Microsoft/hcsshim/pkg/ociwclayer"
	ocicim "github.com/Microsoft/hcsshim/pkg/ociwclayer/cim"
)

func writeBaseCim(t *testing.T, dir, name string, dirs []string, files map[string]string) {
	t.Helper()
	w, err := cimfs.Create(dir, "", name)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range dirs {
		if err := w.AddFile(d, &winio.FileBasicInfo{FileAttributes: windows.FILE_ATTRIBUTE_DIRECTORY}, 0, nil, nil, nil); err != nil {
			t.Fatalf("add %s: %v", d, err)
		}
	}
	var names []string
	for f := range files {
		names = append(names, f)
	}
	sort.Strings(names)
	for _, f := range names {
		if err := w.AddFile(f, &winio.FileBasicInfo{FileAttributes: windows.FILE_ATTRIBUTE_NORMAL}, int64(len(files[f])), nil, nil, nil); err != nil {
			t.Fatalf("add %s: %v", f, err)
		}
		if _, err := w.Write([]byte(files[f])); err != nil {
			t.Fatalf("write %s: %v", f, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cimfs.DestroyCim(context.Background(), filepath.Join(dir, name))
		// A CIM's files stay open until the last file object on a volume it was
		// mounted at closes, which the cache manager does some time after the
		// volume is unmounted.
		for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
			err := os.RemoveAll(dir)
			if err == nil {
				return
			}
			if time.Now().After(deadline) {
				t.Errorf("remove CIMs: %v", err)
				return
			}
		}
	})
}

func createScratch(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	h, err := vhd.CreateVirtualDisk(filepath.Join(dir, "sandbox.vhdx"), vhd.VirtualDiskAccessNone, vhd.CreateVirtualDiskFlagNone, &vhd.CreateVirtualDiskParameters{
		Version:  2,
		Version2: vhd.CreateVersion2{MaximumSize: 1 << 30, BlockSizeInBytes: 1 << 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(windows.Handle(h)) //nolint:errcheck
	if err := computestorage.FormatWritableLayerVhd(context.Background(), windows.Handle(h)); err != nil {
		t.Fatal(err)
	}
}

func mountScratch(t *testing.T, scratch, cimPath, target string, change func(root string)) {
	t.Helper()
	ctx := context.Background()
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	root, err := ocicim.MountScratch(ctx, scratch, cimPath, target)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := ocicim.Unmount(ctx, target); err != nil {
			t.Fatal(err)
		}
	}()
	change(root)
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func listDir(t *testing.T, p string) []string {
	t.Helper()
	es, err := os.ReadDir(p)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range es {
		names = append(names, e.Name())
	}
	return names
}

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for p, data := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, p), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func removeAll(t *testing.T, root string, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if _, err := os.Lstat(filepath.Join(root, p)); err != nil {
			t.Fatalf("remove %s: %v", p, err)
		}
		if err := os.RemoveAll(filepath.Join(root, p)); err != nil {
			t.Fatal(err)
		}
	}
}

// scratchState holds the directories a scratch volume keeps its own state in,
// which show in its root.
var scratchState = map[string]bool{"WcSandboxState": true, "System Volume Information": true}

// checkTree compares the files and directories under root, other than the
// scratch volume's own state, with want, which maps each relative path to its
// content, or to "/" for a directory.
func checkTree(t *testing.T, root string, want map[string]string) {
	t.Helper()
	got := map[string]string{}
	err := filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
		if err != nil || p == root {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		if scratchState[rel] {
			return filepath.SkipDir
		}
		if fi.IsDir() {
			got[rel] = "/"
			return nil
		}
		b, err := os.ReadFile(p)
		got[rel] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for p, w := range want {
		if g, ok := got[p]; !ok {
			t.Errorf("%s is missing from %s", p, root)
		} else if g != w {
			t.Errorf("%s holds %q, want %q", p, g, w)
		}
	}
	for p := range got {
		if _, ok := want[p]; !ok {
			t.Errorf("%s holds unexpected %s", root, p)
		}
	}
}

// attachLikeShim attaches UnionFS to the scratch the way the runhcs shim does
// for a container, without recording anything itself.
func attachLikeShim(t *testing.T, scratch, cimPath string, f func(root string)) {
	t.Helper()
	ctx := context.Background()
	g, err := guid.NewV4()
	if err != nil {
		t.Fatal(err)
	}
	volume, err := cimfs.Mount(cimPath, g, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer cimfs.Unmount(volume) //nolint:errcheck
	withActivatedScratch(t, scratch, func(mountPath string) {
		if err := computestorage.AttachOverlayFilter(ctx, mountPath, computestorage.LayerData{
			FilterType: hcsschema.UnionFS,
			Layers:     []hcsschema.Layer{{Id: g.String(), Path: filepath.Join(volume, "Files")}},
		}); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := computestorage.DetachOverlayFilter(ctx, mountPath, hcsschema.UnionFS); err != nil {
				t.Fatal(err)
			}
		}()
		f(mountPath + `\`)
	})
}

// A scratch layer mounted over a layer CIM and changed in several mount
// sessions shows every change to a later mount, its own or a container's, and
// exports as an OCI layer that imports into a CIM with the same contents.
func TestCimScratchMountExportImport(t *testing.T) {
	if !cimfs.IsCimFSSupported() {
		t.Skip("CimFS is not supported on this host")
	}
	if err := winio.EnableProcessPrivileges([]string{winio.SeBackupPrivilege, winio.SeRestorePrivilege}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	root := t.TempDir()
	cimDir := filepath.Join(root, "cim-layers")
	if err := os.MkdirAll(cimDir, 0o755); err != nil {
		t.Fatal(err)
	}
	baseCim := filepath.Join(cimDir, "base.cim")
	writeBaseCim(t, cimDir, "base.cim",
		[]string{`Files`, `Files\Windows`, `Files\deldir`, `Files\sub`, `Files\opq`},
		map[string]string{
			`Files\Windows\w.txt`: "w",
			`Files\keep.txt`:      "keep",
			`Files\mod.txt`:       "old",
			`Files\del.txt`:       "del",
			`Files\recr.txt`:      "old",
			`Files\deldir\x.txt`:  "x",
			`Files\sub\a.txt`:     "a",
			`Files\sub\b.txt`:     "b",
			`Files\opq\o.txt`:     "o",
		})

	final := map[string]string{
		`Windows`:       "/",
		`Windows\w.txt`: "w",
		`keep.txt`:      "keep",
		`mod.txt`:       "new",
		`new.txt`:       "new",
		`recr.txt`:      "again",
		`newdir`:        "/",
		`newdir\n.txt`:  "n",
		`sub`:           "/",
		`opq`:           "/",
		`opq\n.txt`:     "n",
	}
	scratch := filepath.Join(root, "scratch")
	createScratch(t, scratch)
	target := filepath.Join(root, "rw")
	mountScratch(t, scratch, baseCim, target, func(r string) {
		writeFiles(t, r, map[string]string{"mod.txt": "new", "new.txt": "new", `newdir\n.txt`: "n"})
		removeAll(t, r, "del.txt", "recr.txt", "deldir", "opq")
	})
	mountScratch(t, scratch, baseCim, target, func(r string) {
		removeAll(t, r, `sub\a.txt`, `sub\b.txt`)
		writeFiles(t, r, map[string]string{"recr.txt": "again", `opq\n.txt`: "n"})
	})
	mountScratch(t, scratch, baseCim, target, func(r string) { checkTree(t, r, final) })
	attachLikeShim(t, scratch, baseCim, func(r string) {
		if got := readFile(t, filepath.Join(r, "recr.txt")); got != "again" {
			t.Errorf("recr.txt reads %q in a container's mount", got)
		}
		for _, p := range []string{"del.txt", "deldir", `opq\o.txt`, `sub\a.txt`} {
			if _, err := os.Stat(filepath.Join(r, p)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s in a container's mount: %v", p, err)
			}
		}
	})
	mountScratch(t, scratch, baseCim, target, func(r string) { checkTree(t, r, final) })

	var buf bytes.Buffer
	if err := ociwclayer.ExportCimScratchToTar(ctx, &buf, scratch, baseCim); err != nil {
		t.Fatal(err)
	}
	if got := listDir(t, scratch); len(got) != 1 || got[0] != "sandbox.vhdx" {
		t.Errorf("scratch holds %v after export, want only sandbox.vhdx", got)
	}
	var whiteouts, files []string
	tr := tar.NewReader(bytes.NewReader(buf.Bytes()))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		switch {
		case strings.Contains(h.Name, ociwclayer.WhiteoutPrefix):
			if len(files) > 0 {
				t.Errorf("whiteout %s follows files", h.Name)
			}
			whiteouts = append(whiteouts, h.Name)
		case h.Typeflag == tar.TypeReg && strings.HasPrefix(h.Name, "Files/"):
			files = append(files, h.Name)
		}
	}
	sort.Strings(whiteouts)
	sort.Strings(files)
	if want := []string{"Files/.wh.del.txt", "Files/.wh.deldir", "Files/.wh.opq", "Files/sub/.wh.a.txt", "Files/sub/.wh.b.txt"}; strings.Join(whiteouts, " ") != strings.Join(want, " ") {
		t.Errorf("whiteouts %v, want %v", whiteouts, want)
	}
	if want := []string{"Files/mod.txt", "Files/new.txt", "Files/newdir/n.txt", "Files/opq/n.txt", "Files/recr.txt"}; strings.Join(files, " ") != strings.Join(want, " ") {
		t.Errorf("files %v, want %v", files, want)
	}

	baseLayer := filepath.Join(root, "base")
	layer := filepath.Join(root, "layer")
	writeBaseHives(t, baseLayer)
	layerCim := filepath.Join(cimDir, "layer.cim")
	if _, err := ocicim.ImportCimLayerFromTar(ctx, bytes.NewReader(buf.Bytes()), layer, layerCim, []string{baseLayer}, []string{baseCim}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cimfs.DestroyCim(ctx, layerCim) })

	ro := filepath.Join(root, "ro")
	if err := os.MkdirAll(ro, 0o755); err != nil {
		t.Fatal(err)
	}
	mounted, err := ocicim.MountReadOnly(ctx, layerCim, ro)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := ocicim.Unmount(ctx, ro); err != nil {
			t.Fatal(err)
		}
	}()
	checkTree(t, mounted, final)
	if err := os.WriteFile(filepath.Join(mounted, "w.txt"), nil, 0o644); err == nil {
		t.Error("wrote to a read-only mount")
	}
	if err := ocicim.Unmount(ctx, filepath.Join(root, "base")); !errors.Is(err, ocicim.ErrNotCimMount) {
		t.Errorf("unmount of a plain directory: %v", err)
	}
}

// A scratch a container used first, without changing anything in Windows,
// mounts afterwards, and keeps what the container deleted.
func TestCimScratchMountAfterContainer(t *testing.T) {
	if !cimfs.IsCimFSSupported() {
		t.Skip("CimFS is not supported on this host")
	}
	root := t.TempDir()
	cimDir := filepath.Join(root, "cim-layers")
	if err := os.MkdirAll(cimDir, 0o755); err != nil {
		t.Fatal(err)
	}
	baseCim := filepath.Join(cimDir, "base.cim")
	writeBaseCim(t, cimDir, "base.cim", []string{`Files`, `Files\Windows`},
		map[string]string{`Files\Windows\w.txt`: "w", `Files\License.txt`: "l"})
	scratch := filepath.Join(root, "scratch")
	createScratch(t, scratch)
	attachLikeShim(t, scratch, baseCim, func(r string) { removeAll(t, r, "License.txt") })
	target := filepath.Join(root, "rw")
	want := map[string]string{`Windows`: "/", `Windows\w.txt`: "w"}
	mountScratch(t, scratch, baseCim, target, func(r string) { checkTree(t, r, want) })
	attachLikeShim(t, scratch, baseCim, func(r string) { checkTree(t, r, want) })
	mountScratch(t, scratch, baseCim, target, func(r string) { checkTree(t, r, want) })
}

// A mount's root shows the layer contents, its target is a plain directory
// holding only the mount record, and Unmount removes the record.
func TestCimMountReturnsRoot(t *testing.T) {
	if !cimfs.IsCimFSSupported() {
		t.Skip("CimFS is not supported on this host")
	}
	ctx := context.Background()
	root := t.TempDir()
	cimDir := filepath.Join(root, "cim-layers")
	if err := os.MkdirAll(cimDir, 0o755); err != nil {
		t.Fatal(err)
	}
	baseCim := filepath.Join(cimDir, "base.cim")
	writeBaseCim(t, cimDir, "base.cim", []string{`Files`, `Files\Windows`},
		map[string]string{`Files\Windows\w.txt`: "w", `Files\License.txt`: "l"})
	scratch := filepath.Join(root, "scratch")
	createScratch(t, scratch)
	want := map[string]string{`Windows`: "/", `Windows\w.txt`: "w", `License.txt`: "l"}
	for name, mount := range map[string]func(target string) (string, error){
		"scratch":   func(target string) (string, error) { return ocicim.MountScratch(ctx, scratch, baseCim, target) },
		"read-only": func(target string) (string, error) { return ocicim.MountReadOnly(ctx, baseCim, target) },
	} {
		t.Run(name, func(t *testing.T) {
			target := filepath.Join(root, "mount-"+name)
			mounted, err := mount(target)
			if err != nil {
				t.Fatal(err)
			}
			fi, err := os.Lstat(mounted)
			if err != nil {
				t.Fatal(err)
			}
			if !fi.IsDir() {
				t.Errorf("mounted root %s has mode %v", mounted, fi.Mode())
			}
			checkTree(t, mounted, want)
			if names := listDir(t, target); len(names) != 0 {
				t.Errorf("mount target holds %v", names)
			}
			if r, err := ocicim.Root(target); err != nil || r != mounted {
				t.Errorf("Root(%s) = %q, %v, want %q", target, r, err, mounted)
			}
			if err := ocicim.Unmount(ctx, target); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(mounted); err == nil {
				t.Errorf("%s is still reachable after Unmount", mounted)
			}
			if _, err := ocicim.Root(target); !errors.Is(err, ocicim.ErrNotCimMount) {
				t.Errorf("Root after Unmount: %v, want ErrNotCimMount", err)
			}
			if err := ocicim.Unmount(ctx, target); !errors.Is(err, ocicim.ErrNotCimMount) {
				t.Errorf("second Unmount: %v, want ErrNotCimMount", err)
			}
		})
	}
}

// A non-empty directory a scratch gained in one mount session, directly under
// the mounted root, is removed in the next and stays removed in the one after.
func TestCimScratchRemovesTopLevelDirectory(t *testing.T) {
	if !cimfs.IsCimFSSupported() {
		t.Skip("CimFS is not supported on this host")
	}
	root := t.TempDir()
	cimDir := filepath.Join(root, "cim-layers")
	if err := os.MkdirAll(cimDir, 0o755); err != nil {
		t.Fatal(err)
	}
	baseCim := filepath.Join(cimDir, "base.cim")
	writeBaseCim(t, cimDir, "base.cim", []string{`Files`, `Files\Windows`},
		map[string]string{`Files\Windows\w.txt`: "w", `Files\License.txt`: "l"})
	scratch := filepath.Join(root, "scratch")
	createScratch(t, scratch)
	target := filepath.Join(root, "rw")
	mountScratch(t, scratch, baseCim, target, func(r string) {
		writeFiles(t, r, map[string]string{`ctx\a\b.txt`: "b", `ctx\c.txt`: "c"})
	})
	mountScratch(t, scratch, baseCim, target, func(r string) { removeAll(t, r, "ctx") })
	mountScratch(t, scratch, baseCim, target, func(r string) {
		checkTree(t, r, map[string]string{`Windows`: "/", `Windows\w.txt`: "w", `License.txt`: "l"})
	})
}

// Mounting scratch layers and layer CIMs over and over leaves the system
// running. Bind filter mappings of them crashed Windows Server 2022 within a
// few dozen mounts.
func TestCimMountsRepeatedly(t *testing.T) {
	if !cimfs.IsCimFSSupported() {
		t.Skip("CimFS is not supported on this host")
	}
	ctx := context.Background()
	root := t.TempDir()
	cimDir := filepath.Join(root, "cim-layers")
	if err := os.MkdirAll(cimDir, 0o755); err != nil {
		t.Fatal(err)
	}
	baseCim := filepath.Join(cimDir, "base.cim")
	writeBaseCim(t, cimDir, "base.cim", []string{`Files`, `Files\Windows`},
		map[string]string{`Files\Windows\w.txt`: "w", `Files\License.txt`: "l"})
	rw := filepath.Join(root, "rw")
	ro := filepath.Join(root, "ro")
	for i := 0; i < 100; i++ {
		scratch := filepath.Join(root, "scratch")
		createScratch(t, scratch)
		mountScratch(t, scratch, baseCim, rw, func(r string) { removeAll(t, r, "License.txt") })
		mountScratch(t, scratch, baseCim, rw, func(r string) {
			checkTree(t, r, map[string]string{`Windows`: "/", `Windows\w.txt`: "w"})
		})
		if err := os.RemoveAll(scratch); err != nil {
			t.Fatal(err)
		}
		mounted, err := ocicim.MountReadOnly(ctx, baseCim, ro)
		if err != nil {
			t.Fatal(err)
		}
		if got := readFile(t, filepath.Join(mounted, "License.txt")); got != "l" {
			t.Fatalf("read-only mount License.txt = %q", got)
		}
		if err := ocicim.Unmount(ctx, ro); err != nil {
			t.Fatal(err)
		}
	}
}

// writeBaseHives creates the registry hives an imported base layer keeps for
// the layers above it to merge their hive deltas into.
func writeBaseHives(t *testing.T, layerPath string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(layerPath, wclayer.HivesPath), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"SYSTEM_BASE", "SOFTWARE_BASE", "SAM_BASE", "SECURITY_BASE", "DEFAULTUSER_BASE"} {
		var h winapi.ORHKey
		if err := winapi.ORCreateHive(&h); err != nil {
			t.Fatal(err)
		}
		err := winapi.ORSaveHive(h, filepath.Join(layerPath, wclayer.HivesPath, name), 10, 0)
		if cErr := winapi.ORCloseHive(h); cErr != nil {
			t.Fatal(cErr)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

func withActivatedScratch(t *testing.T, scratch string, f func(volume string)) {
	t.Helper()
	ctx := context.Background()
	if err := wclayer.ActivateLayer(ctx, scratch); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := wclayer.DeactivateLayer(ctx, scratch); err != nil {
			t.Fatal(err)
		}
	}()
	volume, err := wclayer.GetLayerMountPath(ctx, scratch)
	if err != nil {
		t.Fatal(err)
	}
	f(volume)
}

// A fresh scratch, as a snapshotter creates it with the container's sandbox
// state, takes a rename over an image file as the first change in the file's
// directory, as it does under the runhcs shim.
func TestCimScratchFirstMountRenameOverImageFile(t *testing.T) {
	if !cimfs.IsCimFSSupported() {
		t.Skip("CimFS is not supported on this host")
	}
	root := t.TempDir()
	cimDir := filepath.Join(root, "cim-layers")
	if err := os.MkdirAll(cimDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeBaseCim(t, cimDir, "base.cim",
		[]string{`Files`, `Files\Windows`, `Files\Windows\System32`, `Files\Windows\System32\drivers`, `Files\Windows\System32\drivers\etc`},
		map[string]string{`Files\Windows\System32\drivers\etc\hosts`: "image"})
	scratch := filepath.Join(root, "scratch")
	createScratch(t, scratch)
	withActivatedScratch(t, scratch, func(volume string) {
		if err := os.MkdirAll(filepath.Join(volume, `WcSandboxState\Hives`), 0o755); err != nil {
			t.Fatal(err)
		}
	})
	mountScratch(t, scratch, filepath.Join(cimDir, "base.cim"), filepath.Join(root, "mount"), func(mounted string) {
		tmp := filepath.Join(mounted, "hosts.tmp")
		if err := os.WriteFile(tmp, []byte("replaced"), 0o644); err != nil {
			t.Fatal(err)
		}
		hosts := filepath.Join(mounted, `Windows\System32\drivers\etc\hosts`)
		if err := os.Rename(tmp, hosts); err != nil {
			t.Fatalf("replace an image file first in its directory: %v", err)
		}
		if got := readFile(t, hosts); got != "replaced" {
			t.Errorf("hosts holds %q", got)
		}
	})
}
