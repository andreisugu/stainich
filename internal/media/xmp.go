package media

import (
	"bytes"
	"encoding/xml"
	"errors"
	"strconv"
	"strings"
)

// MaxSidecarBytes caps an XMP packet. A curated sidecar is a few kilobytes of
// text; a megabyte is already generous, and the cap is what lets the upload path
// read the part into memory instead of spooling it to disk.
const MaxSidecarBytes = 1 << 20

// ErrNotXMP is returned for a sidecar that is not an XMP packet: an HTML page, a
// JPEG, or an empty part. The packet is refused rather than stored, because a
// sidecar nothing can read is worse than a missing one.
var ErrNotXMP = errors.New("media: not an XMP packet")

// Sidecar is the subset of an XMP packet PicLite puts on an asset. These are the
// fields a curator edits in darktable or Lightroom and the Immich app expects to
// travel with the file.
type Sidecar struct {
	Description string
	Rating      *int
	Latitude    *float64
	Longitude   *float64
}

// xmpMarkers are the openings an XMP packet may have: the full x:xmpmeta wrapper
// that Lightroom and darktable write, a bare rdf:RDF document, or a lone
// rdf:Description, which is the form used inside a JPEG's APP1 segment.
var xmpMarkers = [][]byte{
	[]byte("xmpmeta"),
	[]byte("rdf:RDF"),
	[]byte("rdf:Description"),
}

// ParseSidecarXMP reads the fields PicLite stores from an XMP packet. Parsing is
// lenient: a truncated packet keeps whatever was read before the break, because
// half a caption is still better than none. What is not lenient is the packet
// check, so a non-XMP part is refused instead of silently ignored.
func ParseSidecarXMP(data []byte) (Sidecar, error) {
	if len(data) == 0 || len(data) > MaxSidecarBytes {
		return Sidecar{}, ErrNotXMP
	}
	isXMP := false
	for _, marker := range xmpMarkers {
		if bytes.Contains(data, marker) {
			isXMP = true
			break
		}
	}
	if !isXMP {
		return Sidecar{}, ErrNotXMP
	}

	var out Sidecar
	dec := xml.NewDecoder(bytes.NewReader(data))
	// Real packets open with an `<?xpacket begin=""?>` pseudo-instruction and
	// occasionally a malformed entity, none of which changes a field value.
	dec.Strict = false

	// pending names the element whose character data is being collected; both
	// shapes occur, an attribute on rdf:Description and a child element.
	pending := ""
	var text strings.Builder
	for {
		tok, err := dec.Token()
		if err != nil {
			break // io.EOF, or a syntax error: keep what was read so far
		}
		switch t := tok.(type) {
		case xml.StartElement:
			for _, attr := range t.Attr {
				out.apply(attr.Name.Local, attr.Value)
			}
			switch t.Name.Local {
			case "Rating", "GPSLatitude", "GPSLongitude", "description":
				pending = t.Name.Local
				text.Reset()
			}
		case xml.CharData:
			if pending != "" {
				text.Write(t)
			}
		case xml.EndElement:
			if pending != "" && t.Name.Local == pending {
				out.apply(pending, text.String())
				pending = ""
			}
		}
	}
	return out, nil
}

// apply folds one XMP name/value pair into the sidecar. Unknown names are
// ignored: a packet carries far more than an asset row can hold.
func (s *Sidecar) apply(local, value string) {
	value = strings.TrimSpace(value)
	if value == "" {
		return
	}
	switch local {
	case "Rating":
		if rating, err := strconv.Atoi(value); err == nil && rating >= -1 && rating <= 5 {
			s.Rating = &rating
		}
	case "Description", "description":
		if s.Description == "" {
			s.Description = strings.Join(strings.Fields(value), " ")
		}
	case "GPSLatitude":
		if lat, ok := parseXMPCoordinate(value, 90); ok {
			s.Latitude = &lat
		}
	case "GPSLongitude":
		if lon, ok := parseXMPCoordinate(value, 180); ok {
			s.Longitude = &lon
		}
	}
}

// parseXMPCoordinate reads a coordinate written either as decimal degrees
// ("48.8583") or as degrees,minutes[,seconds] with a hemisphere suffix
// ("48,51.500N"). Values outside the axis range are refused, so a malformed
// packet cannot place an asset on the wrong continent.
func parseXMPCoordinate(value string, limit float64) (float64, bool) {
	value = strings.TrimSpace(value)
	negative := false
	if value != "" {
		switch value[len(value)-1] {
		case 'N', 'n', 'E', 'e':
			value = value[:len(value)-1]
		case 'S', 's', 'W', 'w':
			negative = true
			value = value[:len(value)-1]
		}
	}
	parts := strings.Split(value, ",")
	if len(parts) > 3 {
		return 0, false
	}
	degrees, err := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
	if err != nil {
		return 0, false
	}
	for i, part := range parts[1:] {
		minutes, err := strconv.ParseFloat(strings.TrimSpace(part), 64)
		if err != nil || minutes < 0 {
			return 0, false
		}
		degrees += minutes / float64(60*ipow(60, i))
	}
	if negative {
		degrees = -degrees
	}
	if degrees < -limit || degrees > limit {
		return 0, false
	}
	return degrees, true
}

func ipow(base, exponent int) int {
	out := 1
	for i := 0; i < exponent; i++ {
		out *= base
	}
	return out
}
