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
