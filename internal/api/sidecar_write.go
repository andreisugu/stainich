package api

// XMP sidecar write-back: the second half of the sidecar story. The import half
// reads the packet the mobile app uploads beside a photo; this half puts the
// fields Stainich owns back on disk, so a description, rating or location edited
// here reaches the original instead of living only in the database.
//
// Cost order, settled in docs/release-todo.md: PUT is idempotent, so the packet
// goes to "<original path>.xmp" in one request with no stat in front of it, and
// the permanent-delete path already knows the path, so it issues one DELETE for
// the same derived path and treats 404 as success. That pair is why no packet
// outlives its asset and no sweep job exists.
//
// Everything here is behind sidecar_write_back, which ships off: with the flag
// off an edit makes no WebDAV request and does no extra work at all.

import (
	"bytes"
	"context"
	"log"
	"time"

	"github.com/andreisugu/stainich/internal/media"
	"github.com/andreisugu/stainich/internal/store"
)

// sidecarWriteTimeout bounds the one PUT or DELETE write-back sends. A slow
// storage host must not pin an edit handler that has already stored its change;
// the request is best-effort, so a timeout is logged and dropped.
const sidecarWriteTimeout = 3 * time.Second

// xmpSidecarMimeType is what the packet is written as. A sidecar is an RDF/XML
// document, and that is the type the readers that look for one expect.
const xmpSidecarMimeType = "application/rdf+xml"

// xmpSidecarPath derives the packet path from the original: "IMG_0001.jpg"
// becomes "IMG_0001.jpg.xmp", beside the original so it travels with it.
func xmpSidecarPath(originalPath string) string { return originalPath + ".xmp" }

// sidecarWriteBack reports whether a packet may be written at all. The config
// flag is the only switch: no storage client means nothing to write through.
func (h *Handler) sidecarWriteBack() bool {
	return h.dav != nil && h.cfg != nil && h.cfg.GetSidecarWriteBack()
}

// sidecarFields reads the display fields an XMP packet carries off an asset row.
func sidecarFields(asset *store.Asset) media.Sidecar {
	var out media.Sidecar
	if asset == nil {
		return out
	}
	if asset.Exif == nil {
		return out
	}
	out.Description = asset.Exif.Description
	out.Rating = asset.Exif.Rating
	out.Latitude = asset.Exif.Latitude
	out.Longitude = asset.Exif.Longitude
	return out
}

// sidecarFieldsChanged reports whether an edit touched what a packet holds.
// Favorite, visibility and date edits deliberately do not count: the packet has
// no field for them, so writing one would be a request that changes nothing.
func sidecarFieldsChanged(before, after media.Sidecar) bool {
	if before.Description != after.Description {
		return true
	}
	if !sameInt(before.Rating, after.Rating) {
		return true
	}
	return !sameFloat(before.Latitude, after.Latitude) ||
		!sameFloat(before.Longitude, after.Longitude)
}

func sameInt(a, b *int) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func sameFloat(a, b *float64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// w5WriteSidecarPacket mirrors a changed edit into the packet beside the
// original. It is called after the row is committed and never returns an error:
// the edit is already stored, so a storage failure is logged and the client
// still gets its 200.
func (h *Handler) w5WriteSidecarPacket(ctx context.Context, before, after *store.Asset) {
	if !h.sidecarWriteBack() || after == nil || after.OriginalPath == "" {
		return
	}
	// An external asset is somebody else's file tree, and a read-only library
	// refuses every write; neither may gain a packet.
	if after.IsExternal || h.readOnlyLibrary(after.OriginalPath) {
		return
	}
	fields := sidecarFields(after)
	if !sidecarFieldsChanged(sidecarFields(before), fields) {
		return
	}
	packet, err := media.EncodeSidecarXMP(&fields)
	if err != nil {
		log.Printf("sidecar: could not encode a packet for %q: %v", after.OriginalFileName, err)
		return
	}
	dest := xmpSidecarPath(after.OriginalPath)
	ctx, cancel := context.WithTimeout(ctx, sidecarWriteTimeout)
	defer cancel()
	if err := h.dav.PutStreamExisting(ctx, dest, bytes.NewReader(packet), int64(len(packet)), xmpSidecarMimeType); err != nil {
		log.Printf("sidecar: could not write %q: %v", dest, err)
	}
}

// w5DeleteSidecarPacket removes the packet that belonged to a purged asset, so
// nothing outlives the file it described. DeleteFile treats a missing object as
// success, which is why a 404 here is not even logged.
func (h *Handler) w5DeleteSidecarPacket(ctx context.Context, asset *store.Asset) {
	if !h.sidecarWriteBack() || asset == nil || asset.OriginalPath == "" {
		return
	}
	dest := xmpSidecarPath(asset.OriginalPath)
	ctx, cancel := context.WithTimeout(ctx, sidecarWriteTimeout)
	defer cancel()
	if err := h.dav.DeleteFile(ctx, dest); err != nil {
		log.Printf("sidecar: could not delete %q: %v", dest, err)
	}
}

// readOnlyLibrary reports whether relPath lives in a library declared
// read_only, which refuses every write including a packet.
func (h *Handler) readOnlyLibrary(relPath string) bool {
	if h.cfg == nil || relPath == "" {
		return false
	}
	_, ok := h.cfg.ReadOnlyLibraryFor(relPath)
	return ok
}
