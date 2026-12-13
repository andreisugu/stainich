//go:build vthumb

package vthumb

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/jpeg"
	"os"
	"testing"
)

// TestFrameDecodesFixture runs only when a real video is pointed at by
// STAINICH_VTHUMB_FIXTURE, because no H.264 sample belongs in the repository.
func TestFrameDecodesFixture(t *testing.T) {
	path := os.Getenv("STAINICH_VTHUMB_FIXTURE")
	if path == "" {
		t.Skip("set STAINICH_VTHUMB_FIXTURE to a video file to run this")
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %q: %v", path, err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		t.Fatalf("stat %q: %v", path, err)
	}
	img, err := Frame(file, info.Size())
	if err != nil {
		t.Fatalf("Frame(%q): %v", path, err)
	}
	if img == nil {
		t.Fatalf("Frame returned no image")
	}
	b := img.Bounds()
	if b.Dx() < 16 || b.Dy() < 16 {
		t.Fatalf("frame is %dx%d, want a real picture", b.Dx(), b.Dy())
	}
	t.Logf("decoded %dx%d from %s", b.Dx(), b.Dy(), path)
}

// TestFrameRejectsGarbage: a file that is not a video must produce an error, not
// a panic and not a blank image.
func TestFrameRejectsGarbage(t *testing.T) {
	path := t.TempDir() + "/not-a-video.mp4"
	if err := os.WriteFile(path, []byte("definitely not an mp4 container"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer file.Close()
	if _, err := Frame(file, int64(len("definitely not an mp4 container"))); err == nil {
		t.Fatalf("Frame accepted a non-video file")
	}
}

// flvAVC builds a minimal legacy-AVC FLV: a sequence header and one keyframe.
// The config bytes are arbitrary — indexing a file never parses parameter sets —
// so this stays small and needs no binary fixture in the repository.
func flvAVC(codec byte) []byte {
	tag := func(data []byte) []byte {
		b := []byte{9, byte(len(data) >> 16), byte(len(data) >> 8), byte(len(data)), 0, 0, 0, 0, 0, 0, 0}
		b = append(b, data...)
		return binary.BigEndian.AppendUint32(b, uint32(len(data)+11))
	}
	seq := append([]byte{0x10 | codec, 0, 0, 0, 0}, []byte("avcC-config")...)
	frame := []byte{0x10 | codec, 1, 0, 0, 0, 0, 0, 0, 1, 0x65}
	return append([]byte{'F', 'L', 'V', 1, 5, 0, 0, 0, 9, 0, 0, 0, 0},
		append(tag(seq), tag(frame)...)...)
}

// TestH264TrackReadsFLV pins the FLV wiring: the demuxer already indexes the
// file, so only the codec guard stands between an AVC FLV and a frame.
func TestH264TrackReadsFLV(t *testing.T) {
	data := flvAVC(7) // flv.VideoAVC
	track, rotation, err := h264Track(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("h264Track(FLV/AVC): %v", err)
	}
	if track == nil || track.Len() != 1 {
		t.Fatalf("h264Track(FLV/AVC) = %v, want one sample", track)
	}
	if rotation != 0 {
		t.Fatalf("h264Track(FLV/AVC) rotation = %d, want 0: an FLV carries no matrix", rotation)
	}
}

// TestH264TrackRefusesFLVHEVC keeps non-H.264 FLV off the decode path: the
// guard must reject codec 12 before any sample is read.
func TestH264TrackRefusesFLVHEVC(t *testing.T) {
	data := flvAVC(12) // flv.VideoHEVC
	if track, _, err := h264Track(bytes.NewReader(data), int64(len(data))); err == nil || track != nil {
		t.Fatalf("h264Track(FLV/HEVC) = %v, %v; want a refusal", track, err)
	}
}

// TestValidPrefixStopsAtTrailingJunk: WhatsApp exports end with a proprietary
// box and stray bytes; the retry must cut at the last complete box.
func TestValidPrefixStopsAtTrailingJunk(t *testing.T) {
	var buf []byte
	add := func(kind string, size int) {
		box := make([]byte, size)
		box[0] = byte(size >> 24)
		box[1] = byte(size >> 16)
		box[2] = byte(size >> 8)
		box[3] = byte(size)
		copy(box[4:8], kind)
		buf = append(buf, box...)
	}
	add("ftyp", 24)
	add("moov", 16)
	good := len(buf)
	add("mdat", 32)
	good += 32
	// trailing bytes that claim to be an enormous box
	buf = append(buf, 0x72, 0xd6, 0xbc, 0xe0, 0x00, 0x00, 0x00, 0x01)
	buf = append(buf, make([]byte, 16)...)

	got := validPrefix(bytes.NewReader(buf), int64(len(buf)))
	if int(got) != good {
		t.Fatalf("validPrefix = %d, want %d", got, good)
	}

	broken := []byte{0xff, 0xff, 0xff, 0xff, 'j', 'u', 'n', 'k', 1, 2, 3, 4}
	if got := validPrefix(bytes.NewReader(broken), int64(len(broken))); got != 0 {
		t.Fatalf("validPrefix on a broken file = %d, want 0", got)
	}
}

// TestFrameAppliesDisplayMatrix is the rotation contract. The coded picture is
// 32x16 with a dark left half and a light right half, and the tkhd matrix says
// how it is to be shown; a quarter turn swaps the thumbnail's dimensions. The
// pixels are read back from the JPEG the thumbnail path would write, at (0,0)
// and at the far corner, so a frame that was merely resized cannot pass.
func TestFrameAppliesDisplayMatrix(t *testing.T) {
	const one = 1 << 16

	cases := []struct {
		name   string
		matrix [9]int32
		w, h   int
		first  string // (0,0)
		last   string // the far corner
	}{
		{"no turn", [9]int32{one, 0, 0, 0, one, 0, 0, 0, 1 << 30}, 32, 16, "dark", "light"},
		{"quarter turn clockwise", [9]int32{0, one, 0, -one, 0, 0, 0, 0, 1 << 30}, 16, 32, "dark", "light"},
		{"quarter turn counter-clockwise", [9]int32{0, -one, 0, one, 0, 0, 0, 0, 1 << 30}, 16, 32, "light", "dark"},
		{"half turn", [9]int32{-one, 0, 0, 0, -one, 0, 0, 0, 1 << 30}, 32, 16, "light", "dark"},
		{"tilted matrix is not guessed", [9]int32{46341, 46341, 0, -46341, 46341, 0, 0, 0, 1 << 30}, 32, 16, "dark", "light"},
		{"scaled matrix is not a turn", [9]int32{one / 2, 0, 0, 0, one / 2, 0, 0, 0, 1 << 30}, 32, 16, "dark", "light"},
		{"mirrored matrix is not a turn", [9]int32{-one, 0, 0, 0, one, 0, 0, 0, 1 << 30}, 32, 16, "dark", "light"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			data := mp4Rotated(c.matrix, 2, 1)
			img, err := Frame(bytes.NewReader(data), int64(len(data)))
			if err != nil {
				t.Fatalf("Frame: %v", err)
			}
			if b := img.Bounds(); b.Dx() != c.w || b.Dy() != c.h {
				t.Fatalf("frame is %dx%d, want %dx%d", b.Dx(), b.Dy(), c.w, c.h)
			}

			var encoded bytes.Buffer
			if err := jpeg.Encode(&encoded, img, &jpeg.Options{Quality: 85}); err != nil {
				t.Fatalf("encode: %v", err)
			}
			shot, err := jpeg.Decode(&encoded)
			if err != nil {
				t.Fatalf("decode: %v", err)
			}

			b := shot.Bounds()
			for _, corner := range []struct {
				name   string
				x, y   int
				wanted string
			}{
				{"top left", b.Min.X, b.Min.Y, c.first},
				{"far corner", b.Max.X - 1, b.Max.Y - 1, c.last},
			} {
				lit := brightness(shot, corner.x, corner.y) > 128
				if lit != (corner.wanted == "light") {
					t.Errorf("%s of the JPEG is %s, want %s", corner.name,
						map[bool]string{true: "light", false: "dark"}[lit], corner.wanted)
				}
			}
		})
	}
}

// brightness is the mean of the channels at one pixel, 0 to 255.
func brightness(img image.Image, x, y int) int {
	r, g, b, _ := img.At(x, y).RGBA()
	return int((r + g + b) / 3 >> 8)
}

// BenchmarkFrame measures what honouring the matrix costs: a quarter turn means
// one more RGBA buffer and one pass over the decoded picture, and a 0° file pays
// neither.
func BenchmarkFrame(b *testing.B) {
	cases := []struct {
		name   string
		matrix [9]int32
	}{
		{"no turn", [9]int32{1 << 16, 0, 0, 0, 1 << 16, 0, 0, 0, 1 << 30}},
		{"quarter turn", [9]int32{0, 1 << 16, 0, -1 << 16, 0, 0, 0, 0, 1 << 30}},
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			data := mp4Rotated(c.matrix, 4, 3)
			reader := bytes.NewReader(data)
			b.SetBytes(int64(len(data)))
			b.ReportAllocs()
			for b.Loop() {
				if _, err := Frame(reader, int64(len(data))); err != nil {
					b.Fatalf("Frame: %v", err)
				}
			}
		})
	}
}

// --- a synthesised H.264 keyframe -------------------------------------------
//
// No H.264 sample belongs in the repository, and the rotation test needs a real
// keyframe to decode. I_PCM macroblocks carry raw samples, so a valid picture
// needs no prediction, no transform and no entropy coded coefficients: a bit
// writer and the syntax elements below are enough.

// bits packs syntax elements most significant bit first.
type bits struct {
	buf []byte
	n   uint
}

func (b *bits) put(v uint32, n uint) {
	for i := int(n) - 1; i >= 0; i-- {
		if b.n == 0 {
			b.buf = append(b.buf, 0)
		}
		if v>>uint(i)&1 == 1 {
			b.buf[len(b.buf)-1] |= 1 << (7 - b.n)
		}
		b.n = (b.n + 1) & 7
	}
}

// ue writes an unsigned Exp-Golomb code, 9.1.
func (b *bits) ue(v uint32) {
	v++
	n := uint(0)
	for 1<<(n+1) <= v {
		n++
	}
	b.put(0, n)
	b.put(v, n+1)
}

// align pads to the next byte boundary, as pcm_alignment_zero_bits does.
func (b *bits) align() { b.n = 0 }

// rbsp closes the RBSP with its stop bit and the zero bits after it.
func (b *bits) rbsp() { b.put(1, 1); b.align() }

// raw appends whole bytes; the caller has aligned first.
func (b *bits) raw(p []byte) { b.buf = append(b.buf, p...) }

// escaped inserts emulation prevention bytes, 7.4.1, so the NAL unit survives
// avc.ParseNAL's unescape.
func escaped(nal []byte) []byte {
	out := make([]byte, 0, len(nal)+8)
	zeros := 0
	for _, c := range nal {
		if zeros == 2 && c <= 3 {
			out = append(out, 3)
			zeros = 0
		}
		out = append(out, c)
		if c == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return out
}

// pcmKeyframe returns an SPS, a PPS and one IDR slice for a picture of mbsW by
// mbsH macroblocks whose left half is dark and whose right half is light, so a
// test can tell a turned picture from a straight one even after JPEG.
func pcmKeyframe(mbsW, mbsH int) (sps, pps, idr []byte) {
	var s bits
	s.put(66, 8)           // profile_idc: baseline, so CAVLC
	s.put(0, 8)            // constraint flags, then two reserved bits
	s.put(10, 8)           // level_idc
	s.ue(0)                // seq_parameter_set_id
	s.ue(0)                // log2_max_frame_num_minus4
	s.ue(2)                // pic_order_cnt_type: 2 keeps POC out of the slice
	s.ue(1)                // max_num_ref_frames
	s.put(0, 1)            // gaps_in_frame_num_value_allowed_flag
	s.ue(uint32(mbsW - 1)) // pic_width_in_mbs_minus1
	s.ue(uint32(mbsH - 1)) // pic_height_in_map_units_minus1
	s.put(1, 1)            // frame_mbs_only_flag
	s.put(1, 1)            // direct_8x8_inference_flag
	s.put(0, 1)            // frame_cropping_flag
	s.put(0, 1)            // vui_parameters_present_flag
	s.rbsp()

	var p bits
	p.ue(0)     // pic_parameter_set_id
	p.ue(0)     // seq_parameter_set_id
	p.put(0, 1) // entropy_coding_mode_flag: CAVLC
	p.put(0, 1) // bottom_field_pic_order_in_frame_present_flag
	p.ue(0)     // num_slice_groups_minus1
	p.ue(0)     // num_ref_idx_l0_default_active_minus1
	p.ue(0)     // num_ref_idx_l1_default_active_minus1
	p.put(0, 1) // weighted_pred_flag
	p.put(0, 2) // weighted_bipred_idc
	p.ue(0)     // pic_init_qp_minus26
	p.ue(0)     // pic_init_qs_minus26
	p.ue(0)     // chroma_qp_index_offset
	p.put(0, 1) // deblocking_filter_control_present_flag
	p.put(0, 1) // constrained_intra_pred_flag
	p.put(0, 1) // redundant_pic_cnt_present_flag
	p.rbsp()

	var i bits
	i.ue(0)     // first_mb_in_slice
	i.ue(7)     // slice_type: 7 % 5 is 2, an I slice
	i.ue(0)     // pic_parameter_set_id
	i.put(0, 4) // frame_num
	i.ue(0)     // idr_pic_id
	i.put(0, 1) // no_output_of_prior_pics_flag
	i.put(0, 1) // long_term_reference_flag
	i.ue(0)     // slice_qp_delta
	for mb := range mbsW * mbsH {
		i.ue(25) // mb_type: I_PCM
		i.align()
		luma := byte(0x40)
		if mb%mbsW >= mbsW/2 {
			luma = 0xc0
		}
		i.raw(bytes.Repeat([]byte{luma}, 256))
		i.raw(bytes.Repeat([]byte{0x80}, 128))
	}
	i.rbsp()

	return escaped(append([]byte{0x67}, s.buf...)),
		escaped(append([]byte{0x68}, p.buf...)),
		escaped(append([]byte{0x65}, i.buf...))
}

func cat(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// mp4Box builds one ISO base media box from its payload parts.
func mp4Box(typ string, parts ...[]byte) []byte {
	payload := cat(parts...)
	n := uint32(8 + len(payload))
	header := []byte{byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}
	return cat(append(header, typ...), payload)
}

func be16(v uint16) []byte { return []byte{byte(v >> 8), byte(v)} }

func be32(v uint32) []byte { return []byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)} }

// mp4Rotated builds a one-track mp4 carrying the given display matrix, so the
// rotation path is exercised without a binary fixture in the repository.
func mp4Rotated(matrix [9]int32, mbsW, mbsH int) []byte {
	sps, pps, idr := pcmKeyframe(mbsW, mbsH)
	sample := cat(be32(uint32(len(idr))), idr)

	w, h := mbsW*16, mbsH*16

	dispW, dispH := w, h
	if matrix[0] == 0 && matrix[4] == 0 { // a quarter turn swaps the display size
		dispW, dispH = h, w
	}

	avcc := cat([]byte{1, 66, 0, 10, 0xff, 0xe1}, be16(uint16(len(sps))), sps,
		[]byte{1}, be16(uint16(len(pps))), pps)

	build := func(offset uint32) []byte {
		stbl := mp4Box("stbl",
			mp4Box("stsd", be32(0), be32(1), mp4Box("avc1",
				make([]byte, 6),  // reserved
				be16(1),          // data_reference_index
				make([]byte, 16), // pre_defined, reserved, pre_defined[3]
				be16(uint16(w)), be16(uint16(h)),
				make([]byte, 50), // resolution, depth, pre_defined
				mp4Box("avcC", avcc))),
			mp4Box("stts", be32(0), be32(1), be32(1), be32(1000)),
			mp4Box("stsc", be32(0), be32(1), be32(1), be32(1), be32(1)),
			mp4Box("stsz", be32(0), be32(0), be32(1), be32(uint32(len(sample)))),
			mp4Box("stss", be32(0), be32(1), be32(1)),
			mp4Box("stco", be32(0), be32(1), be32(offset)),
		)

		tkhd := cat(
			be32(0),          // version 0, flags 0
			be32(0),          // creation_time
			be32(0),          // modification_time
			be32(1),          // track_ID
			be32(0),          // reserved
			be32(1000),       // duration
			be32(0), be32(0), // reserved
			be16(0), be16(0), be16(0), be16(0), // layer, alternate group, volume, reserved
		)
		for _, v := range matrix {
			tkhd = append(tkhd, be32(uint32(v))...)
		}
		tkhd = append(tkhd, cat(be32(uint32(dispW)<<16), be32(uint32(dispH)<<16))...)

		moov := mp4Box("moov",
			mp4Box("mvhd", be32(0), be32(0), be32(0), be32(1000), be32(1000),
				be32(0x00010000), be16(0x0100), make([]byte, 10), // rate, volume, reserved
				be32(0x00010000), be32(0), be32(0), // matrix
				be32(0), be32(0x00010000), be32(0),
				be32(0), be32(0), be32(0), // pre_defined
				be32(2)), // next_track_ID
			mp4Box("trak",
				mp4Box("tkhd", tkhd),
				mp4Box("mdia",
					mp4Box("mdhd", be32(0), be32(0), be32(0), be32(1000), be32(1000), be16(0x55c4), be16(0)),
					mp4Box("hdlr", be32(0), be32(0), []byte("vide"), make([]byte, 12)),
					mp4Box("minf", stbl),
				),
			),
		)

		return cat(
			mp4Box("ftyp", []byte("isom"), be32(0x200), []byte("isomiso2avc1mp41")),
			moov,
			mp4Box("mdat", sample),
		)
	}

	// The chunk offset is the only value that depends on the layout, so build
	// once to learn where the sample lands and once more to write it down.
	first := build(0)
	return build(uint32(len(first) - len(sample)))
}
