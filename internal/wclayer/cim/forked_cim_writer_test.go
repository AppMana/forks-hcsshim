//go:build windows

package cim

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"unsafe"

	"github.com/Microsoft/go-winio"
	"github.com/Microsoft/go-winio/pkg/guid"
	"github.com/Microsoft/hcsshim/pkg/cimfs"
	"golang.org/x/sys/windows"
)

type testEntry struct {
	path string
	info winio.FileBasicInfo
	sd   string
	data string
}

func fileTime(n uint32) windows.Filetime {
	return windows.Filetime{LowDateTime: n, HighDateTime: 31099758}
}

func testDir(path string, t uint32, sd string) testEntry {
	ft := fileTime(t)
	return testEntry{path: path, info: winio.FileBasicInfo{CreationTime: ft, LastAccessTime: ft, LastWriteTime: ft, ChangeTime: ft, FileAttributes: windows.FILE_ATTRIBUTE_DIRECTORY}, sd: sd}
}

func testFile(path, data string) testEntry {
	return testEntry{path: path, info: winio.FileBasicInfo{FileAttributes: windows.FILE_ATTRIBUTE_NORMAL}, data: data}
}

func securityDescriptor(t *testing.T, sddl string) []byte {
	t.Helper()
	if sddl == "" {
		return nil
	}
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		t.Fatal(err)
	}
	return append([]byte(nil), unsafe.Slice((*byte)(unsafe.Pointer(sd)), sd.Length())...)
}

func writeTestEntries(t *testing.T, add func(string, *winio.FileBasicInfo, int64, []byte, []byte, []byte) error, write func([]byte) (int, error), entries []testEntry) {
	t.Helper()
	for _, e := range entries {
		info := e.info
		if err := add(e.path, &info, int64(len(e.data)), securityDescriptor(t, e.sd), nil, nil); err != nil {
			t.Fatalf("add %s: %v", e.path, err)
		}
		if e.data != "" {
			if _, err := write([]byte(e.data)); err != nil {
				t.Fatalf("write %s: %v", e.path, err)
			}
		}
	}
}

const testDirSDDL = "O:BAG:BAD:PAI(A;OICI;FA;;;BA)(A;OICI;0x1200a9;;;BU)"

// A whiteout removes a path and everything below it from the parent layers,
// including directories that are not empty and every entry of a directory,
// which keeps the directory and its metadata.
func TestForkedCimLayerWriterRemovesParentEntries(t *testing.T) {
	if !cimfs.IsCimFSSupported() {
		t.Skip("CimFS is not supported on this host")
	}
	ctx := context.Background()
	root := t.TempDir()
	cimDir := filepath.Join(root, "cim-layers")
	if err := os.MkdirAll(cimDir, 0o755); err != nil {
		t.Fatal(err)
	}
	base, err := cimfs.Create(cimDir, "", "base.cim")
	if err != nil {
		t.Fatal(err)
	}
	writeTestEntries(t, base.AddFile, base.Write, []testEntry{
		testDir(`Files`, 1, ""),
		testDir(`Files\keep`, 2, ""),
		testFile(`Files\keep\a.txt`, "a"),
		testDir(`Files\gone`, 3, ""),
		testFile(`Files\gone\b.txt`, "b"),
		testDir(`Files\gone\sub`, 4, ""),
		testFile(`Files\gone\sub\c.txt`, "c"),
		testDir(`Files\etc`, 5, ""),
		testFile(`Files\etc\hosts`, "h"),
		testFile(`Files\etc\networks`, "n"),
		testFile(`Files\etc\services`, "s"),
		testDir(`Files\w`, 6, ""),
		testDir(`Files\w\s`, 7, ""),
		testDir(`Files\w\s\d`, 8, ""),
		testDir(`Files\w\s\d\etc`, 9, testDirSDDL),
		testFile(`Files\w\s\d\etc\1`, "1"),
		testFile(`Files\w\s\d\etc\2`, "2"),
		testFile(`Files\w\s\d\etc\3`, "3"),
		testDir(`Files\v`, 10, testDirSDDL),
		testDir(`Files\v\only`, 11, ""),
		testFile(`Files\v\only\z.txt`, "z"),
		testDir(`Files\e2`, 12, ""),
		testFile(`Files\e2\f.txt`, "f"),
	})
	if err := base.Close(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cimfs.DestroyCim(ctx, filepath.Join(cimDir, "base.cim")) })

	baseLayer := filepath.Join(root, "base")
	layer := filepath.Join(root, "layer")
	for _, d := range []string{baseLayer, layer} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	childCim := filepath.Join(cimDir, "child.cim")
	w, err := NewForkedCimLayerWriter(ctx, layer, childCim, []string{baseLayer}, []string{filepath.Join(cimDir, "base.cim")})
	if err != nil {
		t.Fatal(err)
	}
	e2 := testDir(`Files\e2`, 99, "")
	writeTestEntries(t, w.Add, w.Write, []testEntry{e2})
	for _, p := range []string{
		`Files\gone`,
		`Files\etc\hosts`, `Files\etc\networks`,
		`Files\w\s\d\etc\1`, `Files\w\s\d\etc\2`, `Files\w\s\d\etc\3`,
		`Files\v\only`,
		`Files\e2\f.txt`,
		`Files\missing`, `Files\nodir\x`,
	} {
		if err := w.Remove(p); err != nil {
			t.Fatalf("remove %s: %v", p, err)
		}
	}
	if err := w.Close(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cimfs.DestroyCim(ctx, childCim) })

	g, err := guid.NewV4()
	if err != nil {
		t.Fatal(err)
	}
	vol, err := cimfs.Mount(childCim, g, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cimfs.Unmount(vol) }()

	for p, want := range map[string][]string{
		`Files`:           {"e2", "etc", "keep", "v", "w"},
		`Files\etc`:       {"services"},
		`Files\w\s\d\etc`: nil,
		`Files\v`:         nil,
		`Files\e2`:        nil,
		`Files\keep`:      {"a.txt"},
	} {
		es, err := os.ReadDir(filepath.Join(vol, p))
		if err != nil {
			t.Errorf("%s: %v", p, err)
			continue
		}
		var got []string
		for _, e := range es {
			got = append(got, e.Name())
		}
		if len(got) != len(want) {
			t.Errorf("%s holds %v, want %v", p, got, want)
			continue
		}
		for i := range got {
			if got[i] != want[i] {
				t.Errorf("%s holds %v, want %v", p, got, want)
				break
			}
		}
	}
	if _, err := os.Stat(filepath.Join(vol, `Files\gone`)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf(`Files\gone: %v`, err)
	}

	for _, want := range []testEntry{
		testDir(`Files\w\s\d\etc`, 9, testDirSDDL),
		testDir(`Files\v`, 10, testDirSDDL),
		e2,
	} {
		p := filepath.Join(vol, want.path)
		f, err := winio.OpenForBackup(p, windows.GENERIC_READ, windows.FILE_SHARE_READ, windows.OPEN_EXISTING)
		if err != nil {
			t.Fatal(err)
		}
		bi, err := winio.GetFileBasicInfo(f)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		if *bi != want.info {
			t.Errorf("%s: basic info %+v, want %+v", want.path, *bi, want.info)
		}
		if want.sd == "" {
			continue
		}
		sd, err := windows.GetNamedSecurityInfo(p, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.GROUP_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			t.Fatal(err)
		}
		if sd.String() != want.sd {
			t.Errorf("%s: security descriptor %s, want %s", want.path, sd.String(), want.sd)
		}
	}
}
