package media

import (
	"math"
	"strings"
	"testing"
)

// sidecarSample is a darktable-shaped packet: the display fields live on
// rdf:Description as attributes, the caption lives in dc:description/rdf:Alt.
const sidecarSample = `<?xpacket begin="" id="W5M0MpCehiHzreSzNTczkc9d"?>
<x:xmpmeta xmlns:x="adobe:ns:meta/" x:xmptk="darktable 4.6">
 <rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#">
  <rdf:Description rdf:about=""
    xmlns:dc="http://purl.org/dc/elements/1.1/"
    xmlns:xmp="http://ns.adobe.com/xap/1.0/"
    xmlns:exif="http://ns.adobe.com/exif/1.0/"
    xmp:Rating="4"
    exif:GPSLatitude="48,51.500N"
    exif:GPSLongitude="2,21.000E">
   <dc:description>
    <rdf:Alt>
     <rdf:li xml:lang="x-default">Ridge at dawn</rdf:li>
    </rdf:Alt>
   </dc:description>
  </rdf:Description>
 </rdf:RDF>
</x:xmpmeta>`

func TestParseSidecarXMPReadsRatingCaptionAndGPS(t *testing.T) {
	meta, err := ParseSidecarXMP([]byte(sidecarSample))
	if err != nil {
		t.Fatalf("parse sidecar: %v", err)
	}
	if meta.Rating == nil || *meta.Rating != 4 {
		t.Fatalf("rating = %v, want 4", meta.Rating)
	}
	if meta.Description != "Ridge at dawn" {
		t.Fatalf("description = %q, want %q", meta.Description, "Ridge at dawn")
	}
	if meta.Latitude == nil || math.Abs(*meta.Latitude-48.8583) > 0.0002 {
		t.Fatalf("latitude = %v, want 48.8583", meta.Latitude)
	}
	if meta.Longitude == nil || math.Abs(*meta.Longitude-2.35) > 0.0002 {
		t.Fatalf("longitude = %v, want 2.35", meta.Longitude)
	}
}

// A packet may carry the caption as an attribute (xmp:Description) and decimal
// degrees instead of the DMS form. Both shapes occur in the wild.
func TestParseSidecarXMPReadsAttributeCaptionAndDecimalGPS(t *testing.T) {
	packet := `<x:xmpmeta xmlns:x="adobe:ns:meta/"><rdf:RDF ` +
		`xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#">` +
		`<rdf:Description xmp:Rating="-1" xmp:Description="Kiosk" ` +
		`exif:GPSLatitude="-33.8688" exif:GPSLongitude="151.2093"/>` +
		`</rdf:RDF></x:xmpmeta>`
	meta, err := ParseSidecarXMP([]byte(packet))
	if err != nil {
		t.Fatalf("parse sidecar: %v", err)
	}
	if meta.Description != "Kiosk" {
		t.Fatalf("description = %q, want %q", meta.Description, "Kiosk")
	}
	if meta.Rating == nil || *meta.Rating != -1 {
		t.Fatalf("rating = %v, want -1", meta.Rating)
	}
	if meta.Latitude == nil || math.Abs(*meta.Latitude+33.8688) > 0.0002 {
		t.Fatalf("latitude = %v, want -33.8688", meta.Latitude)
	}
	if meta.Longitude == nil || math.Abs(*meta.Longitude-151.2093) > 0.0002 {
		t.Fatalf("longitude = %v, want 151.2093", meta.Longitude)
	}
}

// Anything that is not an XMP packet must be refused, not stored: a sidecar
// the parser cannot read would sit beside the original forever unreadable.
func TestParseSidecarXMPRejectsNonXMP(t *testing.T) {
	for _, payload := range []string{
		"<html><body>not a sidecar</body></html>",
		strings.Repeat("A", 4096),
		"",
	} {
		if _, err := ParseSidecarXMP([]byte(payload)); err == nil {
			t.Fatalf("ParseSidecarXMP(%d bytes) accepted a non-XMP payload", len(payload))
		}
	}
}

// Truncated XML still carries the attributes that were read before the break;
// a half-written packet is more useful than nothing, so it must not error out
// once the packet marker is present.
func TestParseSidecarXMPToleratesTruncatedPacket(t *testing.T) {
	packet := `<x:xmpmeta xmlns:x="adobe:ns:meta/"><rdf:RDF>` +
		`<rdf:Description xmp:Rating="3" exif:GPSLatitude="10.5" exif:GPSLongitude="-20.25">`
	meta, err := ParseSidecarXMP([]byte(packet))
	if err != nil {
		t.Fatalf("parse truncated sidecar: %v", err)
	}
	if meta.Rating == nil || *meta.Rating != 3 {
		t.Fatalf("rating = %v, want 3", meta.Rating)
	}
}

// The packet Stainich writes must be one it can read back, or write-back would
// replace a curated .xmp with a file the parser silently drops. Every case here
// is already in the parser's canonical form (single spaces, no leading or
// trailing blank), which is the form a parsed packet hands to the encoder.
func TestEncodeSidecarXMPRoundTrips(t *testing.T) {
	lat, lon := 48.858333, 2.350000
	neg, zero := -33.868800, 0.0
	rating := func(n int) *int { return &n }
	for _, tc := range []struct {
		name string
		in   Sidecar
	}{
		{name: "description only", in: Sidecar{Description: "Ridge at dawn"}},
		{name: "markup in the caption", in: Sidecar{Description: `a & b < c d > e "f" 'g'`}},
		{name: "non-ASCII caption", in: Sidecar{Description: "Été à Tromsø — 霧の谷 4×5"}},
		{name: "rating zero", in: Sidecar{Rating: rating(0)}},
		{name: "rating five", in: Sidecar{Rating: rating(5)}},
		{name: "rating minus one", in: Sidecar{Rating: rating(-1)}},
		{name: "gps north east", in: Sidecar{Latitude: &lat, Longitude: &lon}},
		{name: "gps south east", in: Sidecar{Latitude: &neg, Longitude: &lon}},
		{name: "gps zero", in: Sidecar{Latitude: &zero, Longitude: &zero}},
		{name: "everything", in: Sidecar{
			Description: `Kiosk & "shutter" <test> 霧`,
			Rating:      rating(3),
			Latitude:    &lat,
			Longitude:   &lon,
		}},
		{name: "empty sidecar", in: Sidecar{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			packet, err := EncodeSidecarXMP(&tc.in)
			if err != nil {
				t.Fatalf("encode %q: %v", tc.name, err)
			}
			if len(packet) == 0 || len(packet) > MaxSidecarBytes {
				t.Fatalf("packet is %d bytes, want 1..%d", len(packet), MaxSidecarBytes)
			}
			back, err := ParseSidecarXMP(packet)
			if err != nil {
				t.Fatalf("parse our own packet %q: %v", tc.name, err)
			}
			if back.Description != tc.in.Description {
				t.Fatalf("description round-trip = %q, want %q (packet %s)",
					back.Description, tc.in.Description, packet)
			}
			switch {
			case tc.in.Rating == nil && back.Rating != nil:
				t.Fatalf("rating round-trip = %d, want absent", *back.Rating)
			case tc.in.Rating != nil && (back.Rating == nil || *back.Rating != *tc.in.Rating):
				t.Fatalf("rating round-trip = %v, want %d", back.Rating, *tc.in.Rating)
			}
			for _, axis := range []struct {
				name string
				in   *float64
				out  *float64
				slop float64
			}{
				{name: "latitude", in: tc.in.Latitude, out: back.Latitude, slop: 0.0000005},
				{name: "longitude", in: tc.in.Longitude, out: back.Longitude, slop: 0.0000005},
			} {
				if axis.in == nil {
					if axis.out != nil {
						t.Fatalf("%s round-trip = %v, want absent", axis.name, *axis.out)
					}
					continue
				}
				if axis.out == nil {
					t.Fatalf("%s round-trip absent, want %v", axis.name, *axis.in)
				}
				if math.Abs(*axis.out-*axis.in) > axis.slop {
					t.Fatalf("%s round-trip = %v, want %v", axis.name, *axis.out, *axis.in)
				}
			}
		})
	}
}

// A nil sidecar is a programming error, not an empty packet: the caller decides
// whether an edit is worth writing, and an empty packet would overwrite a
// curated one with nothing.
func TestEncodeSidecarXMPRejectsNil(t *testing.T) {
	if packet, err := EncodeSidecarXMP(nil); err == nil {
		t.Fatalf("EncodeSidecarXMP(nil) = %d bytes, want an error", len(packet))
	}
}
