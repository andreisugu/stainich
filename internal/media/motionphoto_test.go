package media

import (
	"bytes"
	"fmt"
	"image"
	"io"
	"testing"
)

// --- fixtures --------------------------------------------------------------

// motionMP4 builds a minimal appended video: an ftyp box with a sane size and an
// mdat carrying the distinguishable payload.
func motionMP4(payload []byte) []byte {
	ftyp := box("ftyp", append([]byte("isom\x00\x00\x00\x00"), []byte("isommp42")...))
	return concat(ftyp, box("mdat", payload))
}

// withXMPPacket inserts an APP1 XMP segment right after the JPEG's SOI, which is
// where a phone writes it.
func withXMPPacket(jpg []byte, packet string) []byte {
	body := append([]byte("http://ns.adobe.com/xap/1.0/\x00"), packet...)
	out := make([]byte, 0, len(jpg)+len(body)+4)
	out = append(out, 0xFF, 0xD8, 0xFF, 0xE1)
	n := len(body) + 2
	out = append(out, byte(n>>8), byte(n))
	out = append(out, body...)
	return append(out, jpg[2:]...)
}

func stillJPEG(t *testing.T) []byte {
	t.Helper()
	return encodeJPEG(t, image.NewRGBA(image.Rect(0, 0, 64, 48)))
}

const googleV2Packet = `<?xpacket begin="" id="W5M0MpCehiHzreSzNTczkc9d"?>
<x:xmpmeta xmlns:x="adobe:ns:meta/">
 <rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#">
  <rdf:Description rdf:about=""
    xmlns:Container="http://ns.google.com/photos/1.0/container/"
    xmlns:Item="http://ns.google.com/photos/1.0/container/item/">
   <Container:Directory>
    <rdf:Seq>
     <rdf:li rdf:parseType="Resource">
      <Container:Item
        Item:Mime="image/jpeg"
        Item:Semantic="Primary"
        Item:Length="0"
        Item:Padding="0"/>
     </rdf:li>
     <rdf:li rdf:parseType="Resource">
      <Container:Item
        Item:Mime="video/mp4"
        Item:Semantic="MotionPhoto"
        Item:Length="%d"
        Item:Padding="0"/>
     </rdf:li>
    </rdf:Seq>
   </Container:Directory>
  </rdf:Description>
 </rdf:RDF>
</x:xmpmeta>
<?xpacket end="w"?>`

const googleV1Packet = `<?xpacket begin="" id="W5M0MpCehiHzreSzNTczkc9d"?>
<x:xmpmeta xmlns:x="adobe:ns:meta/">
 <rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#">
  <rdf:Description rdf:about=""
    xmlns:GCamera="http://ns.google.com/photos/1.0/camera/"
    GCamera:MicroVideo="1"
    GCamera:MicroVideoVersion="1"
    GCamera:MicroVideoOffset="%d"
    GCamera:MicroVideoPresentationTimestampUs="1500000"/>
 </rdf:RDF>
</x:xmpmeta>
<?xpacket end="w"?>`

func packetf(layout string, n int) string { return fmt.Sprintf(layout, n) }

// --- detection -------------------------------------------------------------

func TestDetectMotionPhotoGoogleV2(t *testing.T) {
	payload := bytes.Repeat([]byte{0x5A}, 4096)
	video := motionMP4(payload)
	still := withXMPPacket(stillJPEG(t), packetf(googleV2Packet, len(video)))
	file := concat(still, video)

	mp, ok := DetectMotionPhoto(bytes.NewReader(file), int64(len(file)))
	if !ok {
		t.Fatal("DetectMotionPhoto = false for a Pixel Container:Directory still")
	}
	if mp.VideoOffset != int64(len(still)) || mp.VideoLength != int64(len(video)) {
		t.Fatalf("range = %d+%d, want %d+%d", mp.VideoOffset, mp.VideoLength, len(still), len(video))
	}
	if mp.MimeType != "video/mp4" {
		t.Fatalf("mime = %q, want video/mp4", mp.MimeType)
	}
	assertSectionIsVideo(t, bytes.NewReader(file), mp, video)
}

func TestDetectMotionPhotoGoogleV1(t *testing.T) {
	payload := bytes.Repeat([]byte{0x11}, 2048)
	video := motionMP4(payload)
	still := withXMPPacket(stillJPEG(t), packetf(googleV1Packet, len(video)))
	file := concat(still, video)

	mp, ok := DetectMotionPhoto(bytes.NewReader(file), int64(len(file)))
	if !ok {
		t.Fatal("DetectMotionPhoto = false for a GCamera:MicroVideo still")
	}
	if mp.VideoOffset != int64(len(still)) || mp.VideoLength != int64(len(video)) {
		t.Fatalf("range = %d+%d, want %d+%d", mp.VideoOffset, mp.VideoLength, len(still), len(video))
	}
	assertSectionIsVideo(t, bytes.NewReader(file), mp, video)
}

func TestDetectMotionPhotoSamsung(t *testing.T) {
	payload := bytes.Repeat([]byte{0x22}, 1024)
	video := motionMP4(payload)
	still := stillJPEG(t)
	file := concat(still, samsungMarker, video)

	mp, ok := DetectMotionPhoto(bytes.NewReader(file), int64(len(file)))
	if !ok {
		t.Fatal("DetectMotionPhoto = false for a MotionPhoto_Data still")
	}
	wantOffset := int64(len(still) + len(samsungMarker))
	if mp.VideoOffset != wantOffset || mp.VideoLength != int64(len(video)) {
		t.Fatalf("range = %d+%d, want %d+%d", mp.VideoOffset, mp.VideoLength, wantOffset, len(video))
	}
	assertSectionIsVideo(t, bytes.NewReader(file), mp, video)
}

// TestDetectMotionPhotoSamsungPadding: alignment bytes between the marker and the
// ftyp box are tolerated, because the ftyp check is what confirms the offset.
func TestDetectMotionPhotoSamsungPadding(t *testing.T) {
	video := motionMP4(bytes.Repeat([]byte{0x33}, 512))
	file := concat(stillJPEG(t), samsungMarker, []byte{0, 0, 0, 0}, video)

	mp, ok := DetectMotionPhoto(bytes.NewReader(file), int64(len(file)))
	if !ok {
		t.Fatal("DetectMotionPhoto = false with padding after the marker")
	}
	assertSectionIsVideo(t, bytes.NewReader(file), mp, video)
}

func TestDetectMotionPhotoPlainJPEG(t *testing.T) {
	still := stillJPEG(t)
	if _, ok := DetectMotionPhoto(bytes.NewReader(still), int64(len(still))); ok {
		t.Fatal("a plain JPEG was reported as a motion photo")
	}
	// An MP4 next to nothing is not a motion photo either: the still has to be a
	// still.
	video := motionMP4(bytes.Repeat([]byte{0x44}, 256))
	if _, ok := DetectMotionPhoto(bytes.NewReader(video), int64(len(video))); ok {
		t.Fatal("a bare MP4 was reported as a motion photo")
	}
	if _, ok := DetectMotionPhoto(nil, 0); ok {
		t.Fatal("nil reader was reported as a motion photo")
	}
}

// TestDetectMotionPhotoBogusXMP: every one of these offsets is a lie the still
// could carry, and each must be refused instead of producing a broken range.
func TestDetectMotionPhotoBogusXMP(t *testing.T) {
	video := motionMP4(bytes.Repeat([]byte{0x55}, 512))
	still := stillJPEG(t)
	file := concat(still, video)
	fileSize := len(file)

	cases := map[string]int{
		// Past EOF: offset would be negative.
		"offset past EOF": fileSize + 100,
		// Lands inside the still's own JPEG body, which is not a box.
		"offset into the still": 40,
		// A range shorter than a box header.
		"range too short": 8,
	}
	for name, n := range cases {
		xmp := withXMPPacket(still, packetf(googleV1Packet, n))
		candidate := concat(xmp, video)
		if mp, ok := DetectMotionPhoto(bytes.NewReader(candidate), int64(len(candidate))); ok {
			t.Fatalf("%s: accepted a bogus XMP offset (got %d+%d)", name, mp.VideoOffset, mp.VideoLength)
		}
	}

	// The same for the Container:Directory form: a length that lands on the
	// still's bytes instead of an ftyp box.
	directoryCase := concat(withXMPPacket(still, packetf(googleV2Packet, 40)), video)
	if mp, ok := DetectMotionPhoto(bytes.NewReader(directoryCase), int64(len(directoryCase))); ok {
		t.Fatalf("Container:Directory bogus length accepted (got %d+%d)", mp.VideoOffset, mp.VideoLength)
	}
}

// TestOpenMotionPhotoVideoExact: the section reader has to expose exactly the
// appended MP4, from the ftyp box to the last byte.
func TestOpenMotionPhotoVideoExact(t *testing.T) {
	payload := bytes.Repeat([]byte{0x66}, 300)
	video := motionMP4(payload)
	still := withXMPPacket(stillJPEG(t), packetf(googleV2Packet, len(video)))
	file := concat(still, video)
	ra := bytes.NewReader(file)

	mp, ok := DetectMotionPhoto(ra, int64(len(file)))
	if !ok {
		t.Fatal("DetectMotionPhoto = false")
	}
	sr := OpenMotionPhotoVideo(ra, mp)
	if sr.Size() != int64(len(video)) {
		t.Fatalf("section size = %d, want %d", sr.Size(), len(video))
	}
	got, err := io.ReadAll(sr)
	if err != nil {
		t.Fatalf("read section: %v", err)
	}
	if !bytes.Equal(got, video) {
		t.Fatal("section bytes are not the appended MP4")
	}
	if string(got[4:8]) != "ftyp" {
		t.Fatalf("first box = %q, want ftyp", got[4:8])
	}
}

func TestXMPIntForms(t *testing.T) {
	attr := []byte(`<Container:Item Item:Semantic="MotionPhoto" Item:Length="2048"/>`)
	if n, ok := xmpInt(attr, motionLengthAttr, 0, len(attr)); !ok || n != 2048 {
		t.Fatalf("attribute form = %d, %v", n, ok)
	}
	elem := []byte(`<Item:Length>4096</Item:Length>`)
	if n, ok := xmpInt(elem, motionLengthAttr, 0, len(elem)); !ok || n != 4096 {
		t.Fatalf("element form = %d, %v", n, ok)
	}
	if _, ok := xmpInt([]byte("Item:Length=\"x\""), motionLengthAttr, 0, 64); ok {
		t.Fatal("a non-numeric value was accepted")
	}
	if _, ok := xmpInt(elem, motionLengthAttr, 0, 0); ok {
		t.Fatal("a zero window was accepted")
	}
}

func assertSectionIsVideo(t *testing.T, ra io.ReaderAt, mp MotionPhoto, want []byte) {
	t.Helper()
	got, err := io.ReadAll(OpenMotionPhotoVideo(ra, mp))
	if err != nil {
		t.Fatalf("read appended video: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("appended video = %d bytes, want %d identical bytes", len(got), len(want))
	}
}
