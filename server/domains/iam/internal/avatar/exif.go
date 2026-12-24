package avatar

import (
	"bytes"
	"encoding/binary"
	"image"

	"github.com/akazwz/webp"
)

const (
	jpegMarkerPrefix     = 0xFF
	jpegMarkerSOI        = 0xD8
	jpegMarkerEOI        = 0xD9
	jpegMarkerSOS        = 0xDA
	jpegMarkerAPP1       = 0xE1
	jpegMarkerRST0       = 0xD0
	jpegMarkerRST7       = 0xD7
	jpegMarkerTEM        = 0x01
	tiffTagOrientation   = 0x0112
	tiffTypeShort        = 3
	tiffMagic            = 42
	tiffHeaderMinLen     = 8
	tiffIFDEntryBytes    = 12
	maxTIFFIFDEntries    = 256
	exifOrientationMin   = 1
	exifOrientationMax   = 8
	exifHeaderLen        = 6
	jpegSegmentLengthLen = 2
)

var exifHeaderPrefix = []byte("Exif\x00\x00")

// readWebPEXIFOrientation reads the WebP EXIF metadata chunk and extracts the TIFF IFD0 Orientation tag (0x0112).
// Missing or malformed EXIF chunks return 1 (normal orientation) so valid WebP files are never rejected.
func readWebPEXIFOrientation(raw []byte) int {
	meta, err := webp.DecodeMetadata(bytes.NewReader(raw))
	if err != nil || meta == nil || len(meta.EXIF) == 0 {
		return exifOrientationMin
	}
	exif := meta.EXIF
	// RFC 9649 WebP EXIF chunks start directly with a TIFF header, though some encoders prepend "Exif\x00\x00".
	if bytes.HasPrefix(exif, exifHeaderPrefix) {
		exif = exif[exifHeaderLen:]
	}
	if orient, found := parseTIFFOrientation(exif); found {
		return orient
	}
	return exifOrientationMin
}

// readJPEGEXIFOrientation scans JPEG APP1 segments for the TIFF IFD0 Orientation tag (0x0112).
// Missing or malformed EXIF blocks return 1 (normal orientation) so valid JPEGs are never rejected.
func readJPEGEXIFOrientation(raw []byte) int {
	if len(raw) < 4 || raw[0] != jpegMarkerPrefix || raw[1] != jpegMarkerSOI {
		return exifOrientationMin
	}
	pos := 2
	for pos < len(raw) {
		marker, nextPos, ok := nextJPEGMarker(raw, pos)
		if !ok || marker == jpegMarkerSOS || marker == jpegMarkerEOI {
			return exifOrientationMin
		}
		pos = nextPos
		if isStandaloneJPEGMarker(marker) {
			continue
		}
		payload, segEnd, ok := readJPEGSegmentPayload(raw, pos)
		if !ok {
			return exifOrientationMin
		}
		pos = segEnd
		if marker == jpegMarkerAPP1 {
			if orient, found := parseAPP1EXIFOrientation(payload); found {
				return orient
			}
		}
	}
	return exifOrientationMin
}

func nextJPEGMarker(raw []byte, pos int) (byte, int, bool) {
	for pos < len(raw) && raw[pos] != jpegMarkerPrefix {
		pos++
	}
	for pos < len(raw) && raw[pos] == jpegMarkerPrefix {
		pos++
	}
	if pos >= len(raw) {
		return 0, pos, false
	}
	return raw[pos], pos + 1, true
}

func isStandaloneJPEGMarker(marker byte) bool {
	return marker == jpegMarkerTEM || (marker >= jpegMarkerRST0 && marker <= jpegMarkerRST7)
}

func readJPEGSegmentPayload(raw []byte, pos int) ([]byte, int, bool) {
	if pos+jpegSegmentLengthLen > len(raw) {
		return nil, pos, false
	}
	segLen := int(binary.BigEndian.Uint16(raw[pos : pos+jpegSegmentLengthLen]))
	if segLen < jpegSegmentLengthLen || pos+segLen > len(raw) {
		return nil, pos, false
	}
	return raw[pos+jpegSegmentLengthLen : pos+segLen], pos + segLen, true
}

func parseAPP1EXIFOrientation(payload []byte) (int, bool) {
	if len(payload) < exifHeaderLen+tiffHeaderMinLen || !bytes.Equal(payload[:exifHeaderLen], exifHeaderPrefix) {
		return exifOrientationMin, false
	}
	return parseTIFFOrientation(payload[exifHeaderLen:])
}

func parseTIFFOrientation(tiff []byte) (int, bool) {
	order, ok := readTIFFByteOrder(tiff)
	if !ok || order.Uint16(tiff[2:4]) != tiffMagic {
		return exifOrientationMin, false
	}
	rawIFDOff := order.Uint32(tiff[4:8])
	if rawIFDOff < tiffHeaderMinLen || uint64(rawIFDOff)+2 > uint64(len(tiff)) {
		return exifOrientationMin, false
	}
	ifdOff := int(rawIFDOff)
	count := min(int(order.Uint16(tiff[ifdOff:ifdOff+2])), maxTIFFIFDEntries)
	entryOff := ifdOff + 2
	for range count {
		if uint64(entryOff)+tiffIFDEntryBytes > uint64(len(tiff)) {
			break
		}
		if orient, found := readTIFFOrientationEntry(order, tiff[entryOff:entryOff+tiffIFDEntryBytes]); found {
			return orient, true
		}
		entryOff += tiffIFDEntryBytes
	}
	return exifOrientationMin, false
}

func readTIFFByteOrder(tiff []byte) (binary.ByteOrder, bool) {
	if len(tiff) < tiffHeaderMinLen {
		return nil, false
	}
	if tiff[0] == 'I' && tiff[1] == 'I' {
		return binary.LittleEndian, true
	}
	if tiff[0] == 'M' && tiff[1] == 'M' {
		return binary.BigEndian, true
	}
	return nil, false
}

func readTIFFOrientationEntry(order binary.ByteOrder, entry []byte) (int, bool) {
	tag := order.Uint16(entry[0:2])
	fieldType := order.Uint16(entry[2:4])
	numVals := order.Uint32(entry[4:8])
	if tag != tiffTagOrientation || fieldType != tiffTypeShort || numVals != 1 {
		return exifOrientationMin, false
	}
	val := int(order.Uint16(entry[8:10]))
	if val < exifOrientationMin || val > exifOrientationMax {
		return exifOrientationMin, true
	}
	return val, true
}

// orientationFlipsSourceAxes reports whether applying the given EXIF orientation mirrors the
// source X and/or source Y axes so odd-pixel center crops match transforming before cropping.
func orientationFlipsSourceAxes(orientation int) (bool, bool) {
	switch orientation {
	case 2:
		return true, false
	case 3:
		return true, true
	case 4:
		return false, true
	case 6:
		return false, true
	case 7:
		return true, true
	case 8:
		return true, false
	default:
		return false, false
	}
}

// applyOrientationRGBA transforms a square RGBA image according to EXIF Orientation values 2..8.
func applyOrientationRGBA(src *image.RGBA, orientation int) *image.RGBA {
	if orientation <= exifOrientationMin || orientation > exifOrientationMax {
		return src
	}
	n := src.Bounds().Dx()
	dst := image.NewRGBA(image.Rect(0, 0, n, n))
	for dy := range n {
		for dx := range n {
			var sx, sy int
			switch orientation {
			case 2:
				sx, sy = n-1-dx, dy
			case 3:
				sx, sy = n-1-dx, n-1-dy
			case 4:
				sx, sy = dx, n-1-dy
			case 5:
				sx, sy = dy, dx
			case 6:
				sx, sy = dy, n-1-dx
			case 7:
				sx, sy = n-1-dy, n-1-dx
			case 8:
				sx, sy = n-1-dy, dx
			}
			sOff := src.PixOffset(sx, sy)
			dOff := dst.PixOffset(dx, dy)
			copy(dst.Pix[dOff:dOff+4], src.Pix[sOff:sOff+4])
		}
	}
	return dst
}
