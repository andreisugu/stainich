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

// validPrefix walks the top-level boxes and returns the offset just past the
// last well-formed one, or 0 when the very first box is already broken.
func validPrefix(r io.ReaderAt, size int64) int64 {
	var header [16]byte
	pos := int64(0)
	for pos+8 <= size {
		if _, err := r.ReadAt(header[:8], pos); err != nil {
			return pos
		}
		boxSize := int64(binary.BigEndian.Uint32(header[0:4]))
		headerLen := int64(8)
		if boxSize == 1 {
			if _, err := r.ReadAt(header[8:16], pos+8); err != nil {
				return pos
			}
			boxSize = int64(binary.BigEndian.Uint64(header[8:16]))
			headerLen = 16
		}
		if boxSize < headerLen || pos+boxSize > size {
			return pos
		}
		pos += boxSize
	}
	return pos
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
		track, err := h264Track(candidate.reader, candidate.size)
		if err != nil {
			lastErr = err
			continue
		}
		img, err := firstFrame(track)
		if err != nil {
			lastErr = err
			continue
		}
		return img, nil
	}
	if lastErr == nil {
		lastErr = errors.New("vthumb: no readable video track")
	}
	return nil, lastErr
}

// h264Track opens whichever container this file is and returns its H.264 track.
// The demuxers label the same stream differently — a fourcc in MP4, a codec ID
// in Matroska and FLV — so each is tried and checked before any sample is read,
// which keeps HEVC and VP9 files from costing a decode attempt.
func h264Track(r io.ReaderAt, size int64) (avc.Samples, error) {
	if movie, err := mp4.Open(r, size); err == nil {
		if track := movie.Video(); track != nil && track.Len() > 0 {
			switch track.Codec {
			case "avc1", "avc3":
				return track, nil
			default:
				return nil, fmt.Errorf("vthumb: unsupported codec %q", track.Codec)
			}
		}
	}
	if movie, err := mkv.Open(r, size); err == nil {
		if track := movie.Video(); track != nil && track.Len() > 0 {
			switch track.Codec {
			case "V_MPEG4/ISO/AVC", "V_MPEG4/ISO/AVC1":
				return track, nil
			default:
				return nil, fmt.Errorf("vthumb: unsupported codec %q", track.Codec)
			}
		}
	}
	if file, err := flv.Open(r, size); err == nil {
		if track := file.Video(); track != nil && track.Len() > 0 {
			// Legacy AVC tags carry codec 7; Enhanced RTMP names it "avc1".
			switch {
			case track.CodecID == flv.VideoAVC, track.FourCC == "avc1":
				return track, nil
			default:
				return nil, fmt.Errorf("vthumb: unsupported codec %d/%q", track.CodecID, track.FourCC)
			}
		}
	}
	return nil, errors.New("vthumb: no video track")
}

// firstFrame decodes exactly one picture from the track and releases the rest.
func firstFrame(track avc.Samples) (image.Image, error) {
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
