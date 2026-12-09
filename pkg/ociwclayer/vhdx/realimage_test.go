//go:build windows

package vhdx

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/Microsoft/hcsshim/internal/wclayer"
	"github.com/Microsoft/hcsshim/osversion"
	"github.com/Microsoft/hcsshim/pkg/ociwclayer"
)

const registry = "https://mcr.microsoft.com/v2/"

// baseTag is the tag of the Windows base images for the host's build.
func baseTag(t *testing.T) string {
	t.Helper()
	switch b := osversion.Build(); b {
	case osversion.LTSC2022:
		return "ltsc2022"
	case osversion.LTSC2025:
		return "ltsc2025"
	default:
		t.Fatalf("no Windows base image tag for build %d", b)
		return ""
	}
}

func getJSON(t *testing.T, url, accept string, v any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", accept)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: %s", url, resp.Status)
	}
	if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
}

// baseLayers downloads the layers of the mcr.microsoft.com image repo for
// the host's build, bottom first, verified by digest and kept across tests.
func baseLayers(t *testing.T, repo string) []string {
	t.Helper()
	const index = "application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.oci.image.index.v1+json"
	const manifest = "application/vnd.docker.distribution.manifest.v2+json, application/vnd.oci.image.manifest.v1+json"
	var idx struct {
		Manifests []struct {
			Digest   string
			Platform struct {
				OS           string
				Architecture string
				OSVersion    string `json:"os.version"`
			}
		}
	}
	getJSON(t, registry+repo+"/manifests/"+baseTag(t), index, &idx)
	prefix := fmt.Sprintf("10.0.%d.", osversion.Build())
	digest := ""
	for _, m := range idx.Manifests {
		if m.Platform.OS == "windows" && m.Platform.Architecture == "amd64" && strings.HasPrefix(m.Platform.OSVersion, prefix) {
			digest = m.Digest
			break
		}
	}
	if digest == "" {
		t.Fatalf("%s:%s has no windows/amd64 image for %s", repo, baseTag(t), prefix)
	}
	var m struct{ Layers []struct{ Digest string } }
	getJSON(t, registry+repo+"/manifests/"+digest, manifest, &m)
	dir := filepath.Join(os.TempDir(), "hcsshim-vhdx-base-images")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, l := range m.Layers {
		p := filepath.Join(dir, strings.ReplaceAll(l.Digest, ":", "-")+".tar.gz")
		if _, err := os.Stat(p); err != nil {
			download(t, registry+repo+"/blobs/"+l.Digest, l.Digest, p)
		}
		paths = append(paths, p)
	}
	return paths
}

func download(t *testing.T, url, digest, dst string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: %s", url, resp.Status)
	}
	tmp := dst + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, h), resp.Body)
	if cErr := f.Close(); err == nil {
		err = cErr
	}
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	if got := "sha256:" + hex.EncodeToString(h.Sum(nil)); got != digest {
		t.Fatalf("%s has digest %s", url, got)
	}
	if err := os.Rename(tmp, dst); err != nil {
		t.Fatal(err)
	}
}

func openLayer(t *testing.T, p string) io.ReadCloser {
	t.Helper()
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	z, err := gzip.NewReader(f)
	if err != nil {
		f.Close()
		t.Fatal(err)
	}
	return struct {
		io.Reader
		io.Closer
	}{z, f}
}

// layerEntry is an entry of a layer tar: the layer that added it last.
type layerEntry struct {
	layer int
	hdr   *tar.Header
}

// readEntries returns each name of the layers' tars, slash separated and
// without a trailing slash, with the last layer to write it; whiteouts
// remove names and everything under them.
func readEntries(t *testing.T, layers []string) map[string]layerEntry {
	t.Helper()
	es := map[string]layerEntry{}
	for i, p := range layers {
		r := openLayer(t, p)
		tr := tar.NewReader(r)
		for {
			h, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("read %s: %v", p, err)
			}
			name := strings.TrimSuffix(h.Name, "/")
			if base := path.Base(name); strings.HasPrefix(base, wclayer.WhiteoutPrefix) {
				gone := path.Join(path.Dir(name), strings.TrimPrefix(base, wclayer.WhiteoutPrefix))
				for n := range es {
					if strings.EqualFold(n, gone) || hasPrefixFold(n, gone+"/") {
						delete(es, n)
					}
				}
				continue
			}
			es[name] = layerEntry{i, h}
		}
		r.Close()
	}
	return es
}

func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

// imagePath is where an image entry is found: a file of the image in the
// volume of a scratch over the image, or a Utility VM file in the base
// layer's directory.
func imagePath(volume, baseLayer, name string) string {
	if rest, ok := strings.CutPrefix(name, "Files/"); ok {
		return volume + filepath.FromSlash(rest)
	}
	return filepath.Join(baseLayer, filepath.FromSlash(name))
}

func fileHash(t *testing.T, p string) string {
	t.Helper()
	f, err := os.Open(p)
	if err != nil {
		t.Fatalf("open %s: %v", p, err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// TestVHDXImportBaseImages imports the Nano Server and Server Core base
// images from mcr.microsoft.com as VHDX layer chains, and checks every file
// the image's layers leave against a scratch over the top layer: each regular
// file has its size, each hard link within a layer's files is an NTFS hard
// link to its target, and a link between the image's files and the Utility
// VM's has its target's contents.
func TestVHDXImportBaseImages(t *testing.T) {
	requirePrivileges(t)
	for _, repo := range []string{"windows/nanoserver", "windows/servercore"} {
		t.Run(path.Base(repo), func(t *testing.T) {
			ctx := context.Background()
			layers := baseLayers(t, repo)
			root := t.TempDir()
			var parents []string
			for i, p := range layers {
				dir := filepath.Join(root, fmt.Sprint(i))
				r := openLayer(t, p)
				_, err := ImportLayerFromTar(ctx, r, dir, parents)
				r.Close()
				if err != nil {
					t.Fatalf("import layer %d of %s: %v", i, repo, err)
				}
				checkLayerDir(t, dir)
				parents = append([]string{dir}, parents...)
			}
			v := mountScratch(t, filepath.Join(root, "scratch"), parents)
			base := parents[len(parents)-1]
			es := readEntries(t, layers)
			var files, links int
			for name, e := range es {
				h := e.hdr
				if !strings.HasPrefix(name, "Files/") && !strings.HasPrefix(name, wclayer.UtilityVMFilesPath+"/") {
					continue
				}
				p := imagePath(v, base, name)
				switch h.Typeflag {
				case tar.TypeReg:
					fi, err := os.Lstat(p)
					if err != nil {
						t.Errorf("%s: %v", name, err)
					} else if fi.Size() != h.Size {
						t.Errorf("%s is %d bytes, want %d", name, fi.Size(), h.Size)
					}
					files++
				case tar.TypeLink:
					target := strings.TrimSuffix(h.Linkname, "/")
					te, ok := es[target]
					if !ok || te.layer != e.layer {
						// A later layer replaced the target, so the link
						// keeps the file it had.
						continue
					}
					tp := imagePath(v, base, target)
					if strings.HasPrefix(name, "Files/") == strings.HasPrefix(target, "Files/") && strings.HasPrefix(name, "Files/") {
						a, aErr := os.Lstat(p)
						b, bErr := os.Lstat(tp)
						if aErr != nil || bErr != nil || !os.SameFile(a, b) {
							t.Errorf("%s is not a hard link to %s: %v, %v", name, target, aErr, bErr)
						}
					} else if fileHash(t, p) != fileHash(t, tp) {
						t.Errorf("%s does not hold the contents of %s", name, target)
					}
					links++
				}
			}
			t.Logf("%s: %d layers, %d files and %d hard links checked", repo, len(layers), files, links)
			if files == 0 || links == 0 {
				t.Errorf("%s: %d files and %d hard links checked", repo, files, links)
			}
		})
	}
}

// diffEntryInfo is what a layer diff says of one entry, apart from times.
type diffEntryInfo struct {
	typ byte
	// names are the names of the file in the diff, a hard link counting as
	// a name of the file it links to; which name a diff writes first as
	// the file is its own choice.
	names    string
	size     int64
	data     string
	attrs    string
	security string
}

func (d diffEntryInfo) String() string {
	return fmt.Sprintf("type %c names %q size %d data %.12s attrs %s sd %.24s", d.typ, d.names, d.size, d.data, d.attrs, d.security)
}

// diffEntries reads a layer tar into its entries by name.
func diffEntries(t *testing.T, b []byte) map[string]diffEntryInfo {
	t.Helper()
	es := map[string]diffEntryInfo{}
	links := map[string]string{}
	tr := tar.NewReader(bytes.NewReader(b))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.New()
		if _, err := io.Copy(sum, tr); err != nil {
			t.Fatal(err)
		}
		name := strings.TrimSuffix(h.Name, "/")
		if h.Typeflag == tar.TypeLink {
			links[name] = strings.TrimSuffix(h.Linkname, "/")
			continue
		}
		es[name] = diffEntryInfo{
			typ: h.Typeflag, size: h.Size, data: hex.EncodeToString(sum.Sum(nil)),
			attrs: h.PAXRecords["MSWINDOWS.fileattr"], security: h.PAXRecords["MSWINDOWS.rawsd"],
		}
	}
	groups := map[string][]string{}
	for name, target := range links {
		if _, ok := es[target]; !ok {
			t.Errorf("%s links to %s, which the diff does not hold", name, target)
			continue
		}
		groups[target] = append(groups[target], name)
	}
	for target, names := range groups {
		names = append(names, target)
		sort.Strings(names)
		e := es[target]
		e.names = strings.Join(names, ",")
		for _, n := range names {
			es[n] = e
		}
	}
	return es
}

// changeScratch makes the changes a build step makes in the volume v of a
// scratch over the Nano Server base: new files in a new directory, a file
// replaced, a hard link and a deleted file.
func changeScratch(t *testing.T, v string) {
	t.Helper()
	for name, data := range map[string]string{
		`app\one.txt`:                        "one",
		`app\two.bin`:                        strings.Repeat("two", 4096),
		`Windows\System32\drivers\etc\hosts`: "127.0.0.1 build\r\n",
	} {
		if err := os.MkdirAll(filepath.Dir(v+name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(v+name, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(v+`app\one.txt`, v+`app\one-link.txt`); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(v + "License.txt"); err != nil {
		t.Fatal(err)
	}
}

// TestVHDXDiffMatchesLegacy makes the same changes in a VHDX scratch and in
// a legacy scratch over the Nano Server base, and checks the VHDX diff holds
// exactly the entries the legacy export does, with the same contents,
// attributes and security descriptors: a build commits only its changes.
func TestVHDXDiffMatchesLegacy(t *testing.T) {
	requirePrivileges(t)
	ctx := context.Background()
	layers := baseLayers(t, "windows/nanoserver")
	root := t.TempDir()

	var vhdxParents, legacyParents []string
	for i, p := range layers {
		for _, imp := range []struct {
			dir     string
			parents *[]string
			fn      func(context.Context, io.Reader, string, []string) (int64, error)
		}{
			{filepath.Join(root, "vhdx", fmt.Sprint(i)), &vhdxParents, ImportLayerFromTar},
			{filepath.Join(root, "legacy", fmt.Sprint(i)), &legacyParents, ociwclayer.ImportLayerFromTar},
		} {
			r := openLayer(t, p)
			_, err := imp.fn(ctx, r, imp.dir, *imp.parents)
			r.Close()
			if err != nil {
				t.Fatalf("import layer %d into %s: %v", i, imp.dir, err)
			}
			*imp.parents = append([]string{imp.dir}, *imp.parents...)
		}
	}

	lo := mountScratch(t, filepath.Join(root, "vhdx", "lo"), vhdxParents)
	up := filepath.Join(root, "vhdx", "up")
	changeScratch(t, mountScratch(t, up, vhdxParents))
	var vb bytes.Buffer
	if err := WriteLayerDiff(ctx, &vb, mustMountPath(t, up), lo, up); err != nil {
		t.Fatalf("write the vhdx diff: %v", err)
	}

	ls := filepath.Join(root, "legacy", "scratch")
	if err := wclayer.CreateScratchLayer(ctx, ls, legacyParents); err != nil {
		t.Fatal(err)
	}
	if err := wclayer.ActivateLayer(ctx, ls); err != nil {
		t.Fatal(err)
	}
	if err := wclayer.PrepareLayer(ctx, ls, legacyParents); err != nil {
		wclayer.DeactivateLayer(ctx, ls) //nolint:errcheck
		t.Fatal(err)
	}
	lv, err := wclayer.GetLayerMountPath(ctx, ls)
	if err == nil {
		if !strings.HasSuffix(lv, `\`) {
			lv += `\`
		}
		changeScratch(t, lv)
	}
	uErr := wclayer.UnprepareLayer(ctx, ls)
	dErr := wclayer.DeactivateLayer(ctx, ls)
	if err := errors.Join(err, uErr, dErr); err != nil {
		t.Fatal(err)
	}
	var lb bytes.Buffer
	if err := ociwclayer.ExportLayerToTar(ctx, &lb, ls, legacyParents); err != nil {
		t.Fatalf("export the legacy diff: %v", err)
	}

	got, want := diffEntries(t, vb.Bytes()), diffEntries(t, lb.Bytes())
	names := map[string]bool{}
	for n := range got {
		names[n] = true
	}
	for n := range want {
		names[n] = true
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)
	for _, n := range sorted {
		g, inGot := got[n]
		w, inWant := want[n]
		switch {
		case !inWant:
			t.Errorf("the vhdx diff has %s, which the legacy diff has not: %v", n, g)
		case !inGot:
			t.Errorf("the vhdx diff lacks %s: %v", n, w)
		case g != w:
			t.Errorf("%s differs:\n vhdx   %v\n legacy %v", n, g, w)
		}
	}
	t.Logf("vhdx diff: %d entries, %d bytes; legacy diff: %d entries, %d bytes", len(got), vb.Len(), len(want), lb.Len())
}

func mustMountPath(t *testing.T, dir string) string {
	t.Helper()
	v, err := wclayer.GetLayerMountPath(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(v, `\`) {
		v += `\`
	}
	return v
}
