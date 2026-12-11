//go:build vthumb

// Package vthumb decodes one video frame so a thumbnail can be rendered from it.
//
// It sits behind a build tag on purpose: the decoder is a port of rust_h264, is
// young, and says itself that distributing it may require an H.264 patent
// licence. Build with `-tags vthumb` to include it; the default build keeps
// today's placeholder card and every caller here reports unsupported.
//
// The frame is taken from the first keyframe and decoded through the low-level
// Decoder, not the Video wrapper. That distinction is the whole reason this fits
// in a small box: the wrapper decodes ahead and holds pictures in display order,
// which measured 106-149 MB peak on a 1080p file, while one IDR through the
// low-level API measured 12 MB and 24 ms.
package vthumb

import (
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"io"

	"github.com/gen2brain/demux/flv"
	"github.com/gen2brain/demux/mkv"
	"github.com/gen2brain/demux/mp4"
	"github.com/gen2brain/h264/avc"
)

// Enabled reports whether this build can decode video frames.
func Enabled() bool { return true }

// eachBox walks the boxes that fill [off, end), calling fn with each payload
// range until it returns false, and returns the offset just past the last
// well-formed box. Only a header per box is read, so walking a movie box costs a
// handful of small reads whatever the file weighs.
func eachBox(r io.ReaderAt, off, end int64, fn func(typ string, payload, length int64) bool) int64 {
	var header [16]byte
	for off+8 <= end {
		if _, err := r.ReadAt(header[:8], off); err != nil {
			return off
		}
		boxSize := int64(binary.BigEndian.Uint32(header[0:4]))
		headerLen := int64(8)
		if boxSize == 1 {
			if _, err := r.ReadAt(header[8:16], off+8); err != nil {
				return off
			}
			boxSize = int64(binary.BigEndian.Uint64(header[8:16]))
			headerLen = 16
		}
		if boxSize < headerLen || off+boxSize > end {
			return off
		}
		if !fn(string(header[4:8]), off+headerLen, boxSize-headerLen) {
			return off
		}
		off += boxSize
	}
	return off
}

// validPrefix returns the offset just past the last well-formed top-level box,
// or 0 when the very first box is already broken.
func validPrefix(r io.ReaderAt, size int64) int64 {
	return eachBox(r, 0, size, func(string, int64, int64) bool { return true })
}

// displayMatrix returns the matrix of the track with the given id, out of its
// tkhd box. The demuxer indexes the samples and does not expose the matrix, so
// the movie box is walked here: a header per box and the first 96 bytes of one
// track header, never the media data.
func displayMatrix(r io.ReaderAt, size int64, id uint32) ([9]int32, bool) {
	var (
		matrix [9]int32
		found  bool
	)
	eachBox(r, 0, size, func(typ string, payload, length int64) bool {
		if typ != "moov" {
			return true
		}
		eachBox(r, payload, payload+length, func(typ string, payload, length int64) bool {
			if typ == "trak" && trackMatrix(r, payload, payload+length, id, &matrix) {
				found = true
			}
			return !found
		})
		return !found
	})
	return matrix, found
}

// trackMatrix reads one trak's tkhd and fills out when it belongs to id.
func trackMatrix(r io.ReaderAt, off, end int64, id uint32, out *[9]int32) bool {
	var ok bool
	eachBox(r, off, end, func(typ string, payload, length int64) bool {
		if typ != "tkhd" {
			return true
		}
		ok = readMatrix(r, payload, length, id, out)
		return false
	})
	return ok
}

// readMatrix parses a tkhd payload up to its matrix: the version decides where
// the track id and the nine big-endian 16.16 fixed-point values sit.
func readMatrix(r io.ReaderAt, payload, length int64, id uint32, out *[9]int32) bool {
	var b [96]byte
	if length > int64(len(b)) {
		length = int64(len(b))
	}
	if _, err := r.ReadAt(b[:length], payload); err != nil {
		return false
	}
	idAt, matrixAt := int64(12), int64(40)
	if b[0] == 1 {
		idAt, matrixAt = 20, 52
	}
	if length < matrixAt+36 || binary.BigEndian.Uint32(b[idAt:]) != id {
		return false
	}
	for i := range out {
		out[i] = int32(binary.BigEndian.Uint32(b[matrixAt+int64(4*i):]))
	}
	return true
}

// quarterTurn is the clockwise turn the nine matrix values describe, or 0 when
// they describe something that is not a clean quarter turn. The matrix maps the
// coded frame onto the display — x' = a*x + c*y, y' = b*x + d*y — so a, b, c and
// d are matrix 0, 1, 3 and 4; the rest of the box says nothing about rotation.
// Anything scaled, tilted or mirrored is shown as coded rather than guessed at.
func quarterTurn(m [9]int32) int {
	const one = 1 << 16
	switch {
	case m[0] == one && m[1] == 0 && m[3] == 0 && m[4] == one:
		return 0
	case m[0] == 0 && m[1] == one && m[3] == -one && m[4] == 0:
		return 90
	case m[0] == -one && m[1] == 0 && m[3] == 0 && m[4] == -one:
		return 180
	case m[0] == 0 && m[1] == -one && m[3] == one && m[4] == 0:
		return 270
	}
	return 0
}

// turn returns img with its pixels turned clockwise by deg, or img itself when
// there is nothing to do. A rotated thumbnail needs one more RGBA buffer than a
// straight one and nothing else; the 0° files that make up every file measured
// so far pay neither the buffer nor the pass.
func turn(img *image.RGBA, deg int) *image.RGBA {
	if deg == 0 {
		return img
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	dw, dh := w, h
	if deg != 180 {
		dw, dh = h, w
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := range h {
		row := img.Pix[y*img.Stride:]
		for x := range w {
			var dx, dy int
			switch deg {
			case 90:
				dx, dy = h-1-y, x
			case 180:
				dx, dy = w-1-x, h-1-y
			default: // 270
				dx, dy = y, w-1-x
			}
			src := row[x*4 : x*4+4 : x*4+4]
			out := dst.Pix[dy*dst.Stride+dx*4:]
			out[0], out[1], out[2], out[3] = src[0], src[1], src[2], src[3]
		}
	}
	return dst
}

// Frame decodes the first keyframe of the H.264 stream behind reader. It returns
// at most one picture, so the caller never holds a decoded queue, and it reads
// through the caller's ReaderAt so a ranged reader can fetch only what the
// container header and the first sample need.
func Frame(reader io.ReaderAt, size int64) (image.Image, error) {
	candidates := []struct {
		reader io.ReaderAt
		size   int64
	}{{reader, size}}
	// Some exports append junk after the last box: WhatsApp files carry a
	// proprietary "beam" box and trailing bytes, which makes the MP4 demuxer
	// reject an otherwise readable file. Retrying against the end of the last
	// well-formed box recovers them, and costs nothing when it does not.
	if prefix := validPrefix(reader, size); prefix > 0 && prefix < size {
		candidates = append(candidates, struct {
			reader io.ReaderAt
			size   int64
		}{io.NewSectionReader(reader, 0, prefix), prefix})
	}

	var lastErr error
	for _, candidate := range candidates {
		track, rotation, err := h264Track(candidate.reader, candidate.size)
		if err != nil {
			lastErr = err
			continue
		}
		img, err := firstFrame(track)
		if err != nil {
			lastErr = err
			continue
		}
		return turn(img, rotation), nil
	}
	if lastErr == nil {
		lastErr = errors.New("vthumb: no readable video track")
	}
	return nil, lastErr
}

// h264Track opens whichever container this file is and returns its H.264 track
// and the clockwise turn its display matrix asks for, 0 when it has none. The
// demuxers label the same stream differently — a fourcc in MP4, a codec ID in
// Matroska and FLV — so each is tried and checked before any sample is read,
// which keeps HEVC and VP9 files from costing a decode attempt.
func h264Track(r io.ReaderAt, size int64) (avc.Samples, int, error) {
	if movie, err := mp4.Open(r, size); err == nil {
		if track := movie.Video(); track != nil && track.Len() > 0 {
			switch track.Codec {
			case "avc1", "avc3":
				// Only ISO base media carries the matrix; Matroska and FLV
				// below have no equivalent read here, so they stay at 0.
				matrix, ok := displayMatrix(r, size, track.ID)
				if !ok {
					return track, 0, nil
				}
				return track, quarterTurn(matrix), nil
			default:
				return nil, 0, fmt.Errorf("vthumb: unsupported codec %q", track.Codec)
			}
		}
	}
	if movie, err := mkv.Open(r, size); err == nil {
		if track := movie.Video(); track != nil && track.Len() > 0 {
			switch track.Codec {
			case "V_MPEG4/ISO/AVC", "V_MPEG4/ISO/AVC1":
				return track, 0, nil
			default:
				return nil, 0, fmt.Errorf("vthumb: unsupported codec %q", track.Codec)
			}
		}
	}
	if file, err := flv.Open(r, size); err == nil {
		if track := file.Video(); track != nil && track.Len() > 0 {
			// Legacy AVC tags carry codec 7; Enhanced RTMP names it "avc1".
			switch {
			case track.CodecID == flv.VideoAVC, track.FourCC == "avc1":
				return track, 0, nil
			default:
				return nil, 0, fmt.Errorf("vthumb: unsupported codec %d/%q", track.CodecID, track.FourCC)
			}
		}
	}
	return nil, 0, errors.New("vthumb: no video track")
}

// firstFrame decodes exactly one picture from the track and releases the rest.
func firstFrame(track avc.Samples) (*image.RGBA, error) {
	// The first keyframe is sample 0 for most files, but a stream may open with
	// frames that cannot stand alone.
	index := -1
	for i := 0; i < track.Len(); i++ {
		if _, key := track.SampleTime(i); key {
			index = i
			break
		}
	}
	if index < 0 {
		index = 0
	}

	sample, configBytes, err := track.SampleData(index, nil)
	if err != nil {
		return nil, fmt.Errorf("vthumb: read sample: %w", err)
	}
	config, err := avc.ParseConfig(configBytes)
	if err != nil {
		return nil, fmt.Errorf("vthumb: parse config: %w", err)
	}

	var decoder avc.Decoder
	for _, set := range append(append([][]byte{}, config.SPS...), config.PPS...) {
		nal, ok := avc.ParseNAL(set)
		if !ok {
			return nil, errors.New("vthumb: bad parameter set")
		}
		if _, err := decoder.DecodeNAL(nal); err != nil {
			return nil, fmt.Errorf("vthumb: parameter set: %w", err)
		}
	}

	var pictures []*avc.Picture
	for _, nal := range avc.SplitAVCC(sample, config.LengthSize) {
		out, err := decoder.DecodeNAL(nal)
		if err != nil {
			return nil, fmt.Errorf("vthumb: decode: %w", err)
		}
		pictures = append(pictures, out...)
	}
	pictures = append(pictures, decoder.Flush()...)
	if len(pictures) == 0 {
		return nil, errors.New("vthumb: no frame decoded")
	}

	first := pictures[0]
	defer func() {
		for _, picture := range pictures {
			picture.Release()
		}
	}()
	if first.CropW <= 0 || first.CropH <= 0 {
		return nil, errors.New("vthumb: frame has no size")
	}
	img := image.NewRGBA(image.Rect(0, 0, first.CropW, first.CropH))
	first.ToRGBA(img)
	return img, nil
}
