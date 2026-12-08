//go:build windows

package vhdx

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"

	"github.com/Microsoft/hcsshim/internal/wclayer"
	"github.com/Microsoft/hcsshim/internal/winapi"
	"github.com/Microsoft/hcsshim/osversion"
)

var hiveNames = []string{"SYSTEM", "SOFTWARE", "SAM", "SECURITY", "DEFAULT"}

func requirePrivileges(t *testing.T) {
	t.Helper()
	if err := winio.EnableProcessPrivileges([]string{winio.SeBackupPrivilege, winio.SeRestorePrivilege, winio.SeSecurityPrivilege}); err != nil {
		t.Skipf("the test needs backup and restore privileges: %v", err)
	}
}

// writeHive saves a hive that holds key with the REG_SZ value "layer" set to
// key, or an empty hive when key is empty.
func writeHive(t *testing.T, path, key string) {
	t.Helper()
	var h winapi.ORHKey
	if err := winapi.ORCreateHive(&h); err != nil {
		t.Fatal(err)
	}
	defer winapi.ORCloseHive(h) //nolint:errcheck
	if key != "" {
		// ORCreateKey creates one level of the path at a time.
		k := h
		for _, part := range strings.Split(key, `\`) {
			var sub winapi.ORHKey
			var disp uint32
			if err := winapi.ORCreateKey(k, part, 0, 0, 0, &sub, &disp); err != nil {
				t.Fatal(err)
			}
			if k != h {
				winapi.ORCloseKey(k) //nolint:errcheck
			}
			k = sub
		}
		v, _ := windows.UTF16FromString(key)
		err := winapi.ORSetValue(k, "layer", windows.REG_SZ, (*byte)(unsafe.Pointer(&v[0])), uint32(len(v)*2))
		winapi.ORCloseKey(k) //nolint:errcheck
		if err != nil {
			t.Fatal(err)
		}
	}
	v := osversion.Get()
	if err := winapi.ORSaveHive(h, path, uint32(v.MajorVersion), uint32(v.MinorVersion)); err != nil {
		t.Fatal(err)
	}
}

// hiveHasKey reports whether the hive at path holds key.
// writeSandboxHive writes a hive into a scratch volume's WcSandboxState as
// HCS does, over any hive HCS put there and through the ACL HCS gives the
// directory, with backup semantics.
func writeSandboxHive(t *testing.T, path, key string) {
	t.Helper()
	src := filepath.Join(t.TempDir(), filepath.Base(path))
	writeHive(t, src, key)
	in, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := winio.OpenForBackup(path, windows.GENERIC_WRITE, 0, windows.CREATE_ALWAYS)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if _, err := io.Copy(out, in); err != nil {
		t.Fatal(err)
	}
}

func hiveHasKey(t *testing.T, path, key string) bool {
	t.Helper()
	var h winapi.ORHKey
	if err := winapi.OROpenHive(path, &h); err != nil {
		t.Fatalf("open hive %s: %v", path, err)
	}
	defer winapi.ORCloseHive(h) //nolint:errcheck
	var k winapi.ORHKey
	if err := winapi.OROpenKey(h, key, &k); err != nil {
		return false
	}
	winapi.ORCloseKey(k) //nolint:errcheck
	return true
}

type entry struct {
	name   string
	dir    bool
	data   string
	link   string
	hiveOf string // a hive file holding this key ("" for an empty hive)
	hive   bool
}

func layerTar(t *testing.T, entries []entry) *bytes.Reader {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	mt := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, ModTime: mt, Format: tar.FormatPAX, Mode: 0o644}
		var data []byte
		switch {
		case e.dir:
			h.Typeflag = tar.TypeDir
			h.Mode = 0o755
		case e.link != "":
			h.Typeflag = tar.TypeLink
			h.Linkname = e.link
		case e.hive:
			p := filepath.Join(t.TempDir(), "hive")
			writeHive(t, p, e.hiveOf)
			var err error
			if data, err = os.ReadFile(p); err != nil {
				t.Fatal(err)
			}
			h.Typeflag = tar.TypeReg
		default:
			data = []byte(e.data)
			h.Typeflag = tar.TypeReg
		}
		h.Size = int64(len(data))
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return bytes.NewReader(b.Bytes())
}

func baseEntries() []entry {
	es := []entry{
		{name: "Files/", dir: true},
		{name: "Files/Windows/", dir: true},
		{name: "Files/Windows/System32/", dir: true},
		{name: "Files/Windows/System32/config/", dir: true},
	}
	for _, h := range hiveNames {
		es = append(es, entry{name: "Files/Windows/System32/config/" + h, hive: true})
	}
	return append(es,
		entry{name: "Files/a.txt", data: "a"},
		entry{name: "Files/keep.txt", data: "keep"},
		entry{name: "Files/dir/", dir: true},
		entry{name: "Files/dir/c.txt", data: "c1"},
	)
}

func importLayer(t *testing.T, path string, parents []string, entries []entry) {
	t.Helper()
	if _, err := ImportLayerFromTar(context.Background(), layerTar(t, entries), path, parents); err != nil {
		t.Fatalf("import %s: %v", path, err)
	}
}

// mountScratch makes a scratch over parents in dir, activates it and returns
// its volume, deactivated when the test ends.
func mountScratch(t *testing.T, dir string, parents []string) string {
	t.Helper()
	ctx := context.Background()
	if err := CreateScratch(ctx, dir, parents, 0); err != nil {
		t.Fatalf("scratch %s: %v", dir, err)
	}
	return activate(t, dir)
}

func activate(t *testing.T, dir string) string {
	t.Helper()
	ctx := context.Background()
	if err := wclayer.ActivateLayer(ctx, dir); err != nil {
		t.Fatalf("activate %s: %v", dir, err)
	}
	t.Cleanup(func() { _ = wclayer.DeactivateLayer(ctx, dir) })
	v, err := wclayer.GetLayerMountPath(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if v[len(v)-1] != '\\' {
		v += `\`
	}
	return v
}

func readFile(t *testing.T, path string) (string, bool) {
	t.Helper()
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", false
	} else if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b), true
}

func checkLayerDir(t *testing.T, path string) {
	t.Helper()
	fi, err := os.Stat(filepath.Join(path, LayerVHDXName))
	if err != nil {
		t.Fatalf("%s has no %s: %v", path, LayerVHDXName, err)
	}
	if fi.Mode().Perm()&0o200 != 0 {
		t.Errorf("%s is writable", filepath.Join(path, LayerVHDXName))
	}
	if _, err := os.Stat(filepath.Join(path, ScratchVHDXName)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s still holds %s: %v", path, ScratchVHDXName, err)
	}
	if got, _ := readFile(t, filepath.Join(path, "layout")); got != "vhd-with-hives\n" {
		t.Errorf("layout of %s is %q", path, got)
	}
	es, err := os.ReadDir(filepath.Join(path, "Files"))
	if err != nil || len(es) != 0 {
		t.Errorf("Files of %s: %d entries, %v", path, len(es), err)
	}
	for _, h := range []string{"SYSTEM_BASE", "SOFTWARE_BASE", "SAM_BASE", "SECURITY_BASE", "DEFAULTUSER_BASE"} {
		if _, err := os.Stat(filepath.Join(path, "Hives", h)); err != nil {
			t.Errorf("%s has no hive %s: %v", path, h, err)
		}
	}
}

// TestVHDXLayerChain imports three layers as a chain of differencing VHDXs
// and checks what a scratch over each top holds: files added, replaced,
// deleted through whiteouts and linked, and the registry hives merged with
// each layer's delta.
func TestVHDXLayerChain(t *testing.T) {
	requirePrivileges(t)
	root := t.TempDir()
	l1, l2, l3 := filepath.Join(root, "1"), filepath.Join(root, "2"), filepath.Join(root, "3")

	importLayer(t, l1, nil, baseEntries())
	checkLayerDir(t, l1)

	importLayer(t, l2, []string{l1}, []entry{
		{name: "Files/", dir: true},
		{name: "Files/b.txt", data: "b"},
		{name: "Files/b-link.txt", link: "Files/b.txt"},
		{name: "Files/keep-link.txt", link: "Files/keep.txt"},
		{name: "Files/.wh.a.txt"},
		{name: "Files/dir/", dir: true},
		{name: "Files/dir/c.txt", data: "c2"},
		{name: "Hives/", dir: true},
		{name: "Hives/SOFTWARE_DELTA", hive: true, hiveOf: `Bench\layer2`},
	})
	checkLayerDir(t, l2)
	if !hiveHasKey(t, filepath.Join(l2, "Hives", "SOFTWARE_BASE"), `Bench\layer2`) {
		t.Error("layer 2's SOFTWARE_BASE lacks the key of its delta")
	}

	v := mountScratch(t, filepath.Join(root, "s2"), []string{l2, l1})
	for name, want := range map[string]string{"keep.txt": "keep", "b.txt": "b", "b-link.txt": "b", "keep-link.txt": "keep", `dir\c.txt`: "c2"} {
		if got, ok := readFile(t, v+name); !ok || got != want {
			t.Errorf("layer 2 %s = %q (present %v), want %q", name, got, ok, want)
		}
	}
	if _, ok := readFile(t, v+"a.txt"); ok {
		t.Error("a.txt survived its whiteout in layer 2")
	}

	importLayer(t, l3, []string{l2, l1}, []entry{
		{name: "Files/", dir: true},
		{name: "Files/.wh.dir"},
		{name: "Files/d.txt", data: "d"},
	})
	checkLayerDir(t, l3)
	if !hiveHasKey(t, filepath.Join(l3, "Hives", "SOFTWARE_BASE"), `Bench\layer2`) {
		t.Error("layer 3, with no delta, lacks layer 2's key in its SOFTWARE_BASE")
	}

	v = mountScratch(t, filepath.Join(root, "s3"), []string{l3, l2, l1})
	if _, err := os.Stat(v + "dir"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("dir survived its whiteout in layer 3: %v", err)
	}
	if got, _ := readFile(t, v+"d.txt"); got != "d" {
		t.Errorf("layer 3 d.txt = %q", got)
	}
	if got, _ := readFile(t, v+"b.txt"); got != "b" {
		t.Errorf("layer 3 b.txt = %q", got)
	}
}

// TestVHDXCommitScratch commits a scratch that a container wrote, with its
// registry changes in WcSandboxState as HCS keeps them, as a layer over its
// parent: the files stay, the registry deltas merge into the layer's hives,
// and WcSandboxState does not reach the layer.
func TestVHDXCommitScratch(t *testing.T) {
	requirePrivileges(t)
	ctx := context.Background()
	root := t.TempDir()
	l1 := filepath.Join(root, "1")
	importLayer(t, l1, nil, baseEntries())

	s := filepath.Join(root, "s")
	if err := CreateScratch(ctx, s, []string{l1}, 0); err != nil {
		t.Fatal(err)
	}
	func() {
		if err := wclayer.ActivateLayer(ctx, s); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := wclayer.DeactivateLayer(ctx, s); err != nil {
				t.Fatal(err)
			}
		}()
		v, err := wclayer.GetLayerMountPath(ctx, s)
		if err != nil {
			t.Fatal(err)
		}
		v = filepath.Clean(v) + `\`
		if err := os.WriteFile(v+"written.txt", []byte("w"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(v+`WcSandboxState\Hives`, 0o755); err != nil {
			t.Fatal(err)
		}
		writeSandboxHive(t, v+`WcSandboxState\Hives\Software_Delta`, `Bench\container`)
	}()

	if err := CommitScratch(ctx, s, []string{l1}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	checkLayerDir(t, s)
	if !hiveHasKey(t, filepath.Join(s, "Hives", "SOFTWARE_BASE"), `Bench\container`) {
		t.Error("the committed layer's SOFTWARE_BASE lacks the container's registry change")
	}
	if !hiveHasKey(t, filepath.Join(s, "Hives", "SOFTWARE_DELTA"), `Bench\container`) {
		t.Error("the committed layer does not keep the container's registry change as its SOFTWARE_DELTA")
	}

	v := mountScratch(t, filepath.Join(root, "s2"), []string{s, l1})
	if got, _ := readFile(t, v+"written.txt"); got != "w" {
		t.Errorf("written.txt = %q", got)
	}
	if _, err := os.Stat(v + "WcSandboxState"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("WcSandboxState reached the committed layer: %v", err)
	}
}

// TestVHDXCommitScratchWithoutHives commits scratches over a chain of
// layers that hold no registry hives, as images that are not Windows images
// do: no layer of the chain gets hives.
func TestVHDXCommitScratchWithoutHives(t *testing.T) {
	requirePrivileges(t)
	ctx := context.Background()
	root := t.TempDir()
	var parents []string
	for i, name := range []string{"1", "2", "3"} {
		l := filepath.Join(root, name)
		if err := CreateScratch(ctx, l, parents, 0); err != nil {
			t.Fatal(err)
		}
		v := activate(t, l)
		if err := os.WriteFile(filepath.Join(v, name+".txt"), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := wclayer.DeactivateLayer(ctx, l); err != nil {
			t.Fatal(err)
		}
		if err := CommitScratch(ctx, l, parents); err != nil {
			t.Fatalf("commit layer %d: %v", i+1, err)
		}
		entries, err := os.ReadDir(filepath.Join(l, "Hives"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Errorf("layer %d has hives %v", i+1, entries)
		}
		parents = append([]string{l}, parents...)
	}
	v := mountScratch(t, filepath.Join(root, "s"), parents)
	for _, name := range []string{"1", "2", "3"} {
		if got, _ := readFile(t, v+name+".txt"); got != name {
			t.Errorf("%s.txt = %q", name, got)
		}
	}
}

// TestVHDXWriteLayerDiff writes the changes a container made in a scratch
// over a layer as a layer tar, and imports the tar over the same layer:
// added, replaced, linked and deleted files and directories, and the
// container's registry changes, come through, and unchanged files and the
// volume's own state do not reach the tar.
func TestVHDXWriteLayerDiff(t *testing.T) {
	requirePrivileges(t)
	ctx := context.Background()
	root := t.TempDir()
	l1 := filepath.Join(root, "1")
	importLayer(t, l1, nil, baseEntries())

	lo := mountScratch(t, filepath.Join(root, "lo"), []string{l1})
	up := filepath.Join(root, "up")
	if err := CreateScratch(ctx, up, []string{l1}, 0); err != nil {
		t.Fatal(err)
	}
	v := activate(t, up)
	for name, data := range map[string]string{"a.txt": "a2", "new.txt": "new", `newdir\x.txt`: "x"} {
		if err := os.MkdirAll(filepath.Dir(v+name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(v+name, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(v+"new.txt", v+"new-link.txt"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(v + "keep.txt"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(v+`WcSandboxState\Hives`, 0o755); err != nil {
		t.Fatal(err)
	}
	writeSandboxHive(t, v+`WcSandboxState\Hives\Software_Delta`, `Bench\diff`)

	var b bytes.Buffer
	if err := WriteLayerDiff(ctx, &b, v, lo, up); err != nil {
		t.Fatalf("write the diff: %v", err)
	}
	names := map[string]*tar.Header{}
	tr := tar.NewReader(bytes.NewReader(b.Bytes()))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names[strings.TrimSuffix(h.Name, "/")] = h
	}
	for _, n := range []string{"Files/a.txt", "Files/newdir", "Files/newdir/x.txt", "Files/.wh.keep.txt", "Hives/SOFTWARE_DELTA"} {
		if names[n] == nil {
			t.Errorf("the diff lacks %s", n)
		}
	}
	// The diff writes whichever name of the linked file it reaches first as
	// the file, and the other as a link to it.
	a, l := names["Files/new.txt"], names["Files/new-link.txt"]
	if a == nil || l == nil || (a.Typeflag == tar.TypeLink) == (l.Typeflag == tar.TypeLink) ||
		(a.Typeflag == tar.TypeLink && a.Linkname != "Files/new-link.txt") || (l.Typeflag == tar.TypeLink && l.Linkname != "Files/new.txt") {
		t.Errorf("new.txt and new-link.txt are not one file and a hard link to it: %+v, %+v", a, l)
	}
	for n := range names {
		if strings.HasPrefix(n, "Files/dir") || strings.HasPrefix(n, "Files/Windows") || strings.Contains(n, "WcSandboxState") || strings.Contains(n, "System Volume Information") {
			t.Errorf("the diff holds %s", n)
		}
	}

	l2 := filepath.Join(root, "2")
	if _, err := ImportLayerFromTar(ctx, bytes.NewReader(b.Bytes()), l2, []string{l1}); err != nil {
		t.Fatalf("import the diff: %v", err)
	}
	checkLayerDir(t, l2)
	if !hiveHasKey(t, filepath.Join(l2, "Hives", "SOFTWARE_BASE"), `Bench\diff`) {
		t.Error("the imported diff's SOFTWARE_BASE lacks the container's registry change")
	}
	s := mountScratch(t, filepath.Join(root, "s"), []string{l2, l1})
	for name, want := range map[string]string{"a.txt": "a2", "new.txt": "new", "new-link.txt": "new", `newdir\x.txt`: "x", `dir\c.txt`: "c1"} {
		if got, ok := readFile(t, s+name); !ok || got != want {
			t.Errorf("%s = %q (present %v), want %q", name, got, ok, want)
		}
	}
	if _, ok := readFile(t, s+"keep.txt"); ok {
		t.Error("keep.txt survived the diff")
	}
}

// TestVHDXScratchSize expands a scratch over a layer to the size asked for.
func TestVHDXScratchSize(t *testing.T) {
	requirePrivileges(t)
	ctx := context.Background()
	root := t.TempDir()
	l1 := filepath.Join(root, "1")
	importLayer(t, l1, nil, baseEntries())
	s := filepath.Join(root, "s")
	const size = 40 << 30
	if err := CreateScratch(ctx, s, []string{l1}, size); err != nil {
		t.Fatal(err)
	}
	v := activate(t, s)
	var free, total, totalFree uint64
	p, _ := windows.UTF16PtrFromString(v)
	if err := windows.GetDiskFreeSpaceEx(p, &free, &total, &totalFree); err != nil {
		t.Fatal(err)
	}
	// The volume is the disk less its partition table and reserved partition.
	if total > size || total < size-(1<<30) {
		t.Errorf("scratch volume is %d bytes on a %d byte disk", total, size)
	}
}
