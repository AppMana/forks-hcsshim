package cim

import (
	"encoding/hex"
	"reflect"
	"strings"
	"testing"
)

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Tombstone lists UnionFS wrote on Windows Server 2022 (20348.5622) for paths
// deleted through a mounted scratch.
func TestParseUnionTombstones(t *testing.T) {
	for _, tc := range []struct {
		name string
		data string
		want []UnionTombstone
	}{
		{"one file", "000000000200160000000000000000004c006900630065006e00730065002e0074007800740000000000",
			[]UnionTombstone{{Path: `License.txt`}}},
		{"file, directory and file", "2a0000000200160000000000000000004c006900630065006e00730065002e00740078007400000000004c000000020038000000000000000000570069006e0064006f00770073005c00530079007300740065006d00330032005c0064007200690076006500720073005c006500740063000000000000000000020034000000000000000000570069006e0064006f00770073005c00530079007300740065006d00330032005c00780063006f00700079002e0065007800650000000000",
			[]UnionTombstone{{Path: `License.txt`}, {Path: `Windows\System32\drivers\etc`}, {Path: `Windows\System32\xcopy.exe`}}},
		{"directory deleted and created again", "00000000030038000000000000000000570069006e0064006f00770073005c00530079007300740065006d00330032005c0064007200690076006500720073005c0065007400630000000000",
			[]UnionTombstone{{Path: `Windows\System32\drivers\etc`, Opaque: true}}},
		{"empty", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseUnionTombstones(mustHex(t, tc.data))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestParseUnionTombstonesRejectsUnknownData(t *testing.T) {
	for _, tc := range []struct{ name, data string }{
		{"unknown kind", "000000000400160000000000000000004c006900630065006e00730065002e0074007800740000000000"},
		{"reserved bytes set", "000000000200160001000000000000004c006900630065006e00730065002e0074007800740000000000"},
		{"truncated name", "000000000200160000000000000000004c006900630065006e00730065002e00"},
		{"offset past end", "ff0000000200160000000000000000004c006900630065006e00730065002e0074007800740000000000"},
		{"odd name length", "000000000200150000000000000000004c006900630065006e00730065002e0074007800740000000000"},
		{"parent path", "000000000200040000000000000000002e002e0000000000"},
		{"absolute path", "000000000200040000000000000000005c00610000000000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := parseUnionTombstones(mustHex(t, tc.data)); err == nil {
				t.Fatalf("parsed %+v", got)
			}
		})
	}
}

// The filter lists only a session's new deletions, so the paths a scratch
// hides follow from its lists in order and from what the scratch holds now.
func TestFoldUnionTombstones(t *testing.T) {
	scratch := map[string]bool{
		`recreated.txt`: false,
		`recreated-dir`: true,
		`opaque-dir`:    true,
	}
	inScratch := func(p string) (bool, bool, error) {
		dir, ok := scratch[strings.ToLower(p)]
		return ok, dir, nil
	}
	sessions := [][]UnionTombstone{
		{{Path: `License.txt`}, {Path: `recreated.txt`}, {Path: `recreated-dir`}, {Path: `gone`}, {Path: `Deleted-Again-Dir`, Opaque: true}},
		{{Path: `gone\child.txt`}, {Path: `opaque-dir`, Opaque: true}, {Path: `kept\file.txt`}, {Path: `opaque-dir\x`}},
		{{Path: `deleted-again-dir`}},
	}
	got, err := foldUnionTombstones(sessions, inScratch)
	if err != nil {
		t.Fatal(err)
	}
	want := []UnionTombstone{
		{Path: `deleted-again-dir`},
		{Path: `gone`},
		{Path: `kept\file.txt`},
		{Path: `License.txt`},
		{Path: `opaque-dir`, Opaque: true},
		{Path: `opaque-dir\x`},
		{Path: `recreated-dir`, Opaque: true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}
