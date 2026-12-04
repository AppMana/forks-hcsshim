//go:build windows

package wclayer

import (
	"context"

	"github.com/Microsoft/hcsshim/internal/ot"
)

// NewExportedLayerReader reads a layer exported to root in the Windows
// container layer transport format. Close removes root.
func NewExportedLayerReader(ctx context.Context, root string) LayerReader {
	ctx, span := ot.StartSpan(ctx, "hcsshim::NewExportedLayerReader")
	return &legacyLayerReaderWrapper{ctx: ctx, s: span, legacyLayerReader: newLegacyLayerReader(root)}
}
