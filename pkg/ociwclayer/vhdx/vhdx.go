//go:build windows

// Package vhdx stores Windows container image layers as a chain of
// differencing VHDXs: each layer's VHDX is a child of its parent layer's, so
// a layer's volume holds the whole image up to that layer, and a container
// scratch is a child of the top layer's VHDX.
package vhdx

import (
	"context"
	"errors"
	"io"
)

const (
	// LayerVHDXName is the VHDX of a committed layer, read only.
	LayerVHDXName = "layer.vhdx"
	// ScratchVHDXName is the VHDX of a writable layer.
	ScratchVHDXName = "sandbox.vhdx"
)

var errNotImplemented = errors.New("not implemented")

// ImportLayerFromTar extracts the OCI layer tar stream r as the layer at
// layerPath over parentLayerPaths, highest first.
func ImportLayerFromTar(ctx context.Context, r io.Reader, layerPath string, parentLayerPaths []string) (int64, error) {
	return 0, errNotImplemented
}

// CreateScratch makes the writable VHDX in scratchPath over parentLayerPaths.
func CreateScratch(ctx context.Context, scratchPath string, parentLayerPaths []string, sizeInBytes uint64) error {
	return errNotImplemented
}

// CommitScratch turns the scratch in scratchPath into a layer over
// parentLayerPaths.
func CommitScratch(ctx context.Context, scratchPath string, parentLayerPaths []string) error {
	return errNotImplemented
}
