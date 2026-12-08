//go:build windows

package layers

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/containerd/containerd/api/types"
)

// A vhdx mount is a scratch over a chain of layer directories, highest
// first; the container takes the top layer directory as its one layer.
func TestParseVHDXMount(t *testing.T) {
	parents, _ := json.Marshal([]string{`C:\s\3`, `C:\s\2`, `C:\s\1`})
	wl, err := ParseWCOWLayers([]*types.Mount{{
		Type:    vhdxMountType,
		Source:  `C:\s\4`,
		Options: []string{"rw", parentLayerPathsFlag + string(parents)},
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	l, ok := wl.(*wcowVHDXLayers)
	if !ok {
		t.Fatalf("parsed %T", wl)
	}
	if l.scratchLayerPath != `C:\s\4` || len(l.layerPaths) != 3 || l.layerPaths[0] != `C:\s\3` {
		t.Errorf("parsed %+v", l)
	}
	m, err := MakeMountedWCOWLayers(context.Background(), wl, `\\?\Volume{0}\`)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.MountedLayerPaths) != 1 || m.MountedLayerPaths[0].MountedPath != `C:\s\3` {
		t.Errorf("mounted layers %+v, want only the top layer directory", m.MountedLayerPaths)
	}
}

func TestParseVHDXMountNeedsAParent(t *testing.T) {
	if _, err := ParseWCOWLayers([]*types.Mount{{Type: vhdxMountType, Source: `C:\s\1`, Options: []string{"rw"}}}, nil); err == nil {
		t.Error("parsed a vhdx mount with no parent layers")
	}
}
