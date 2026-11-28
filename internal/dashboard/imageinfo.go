package dashboard

import (
	"bufio"
	"encoding/binary"
	"image"
	"io"
	"os"
)

// iPhone photos often store pixels in sensor orientation and record the display
// orientation in EXIF Orientation (6 = rotate 90° clockwise). Go's image decoder
// ignores EXIF, so dimension measurement and thumbnailing must apply this
// orientation manually — otherwise portrait photos appear sideways.

// jpegOrientation returns the EXIF Orientation (1–8) of a JPEG, or 1 if absent/unreadable.
// Reads only header segments up to SOS without reading image data.
func jpegOrientation(r io.Reader) int {
	br := bufio.NewReader(r)
	var soi [2]byte
	if _, err := io.ReadFull(br, soi[:]); err != nil || soi[0] != 0xFF || soi[1] != 0xD8 {
		return 1
	}
	for {
		b, err := br.ReadByte()
		if err != nil || b != 0xFF {
			return 1
		}
		m, err := br.ReadByte()
		for err == nil && m == 0xFF { // 0xFF padding bytes
			m, err = br.ReadByte()
		}
		if err != nil || m == 0xDA || m == 0xD9 { // SOS/EOI: end of header region
			return 1
		}
		var lb [2]byte
		if _, err := io.ReadFull(br, lb[:]); err != nil {
			return 1
		}
		segLen := int(binary.BigEndian.Uint16(lb[:])) - 2
		if segLen < 0 {
			return 1
		}
		if m == 0xE1 { // APP1 — may contain EXIF (up to ~64KB)
			seg := make([]byte, segLen)
			if _, err := io.ReadFull(br, seg); err != nil {
				return 1
			}
			if o := exifOrientation(seg); o > 0 {
				return o
			}
			continue
		}
		if _, err := br.Discard(segLen); err != nil {
			return 1
		}
	}
}

// exifOrientation reads tag 0x0112 in IFD0 of an "Exif\0\0" APP1 segment.
// Returns 0 if the segment is not EXIF or does not contain the tag.
func exifOrientation(seg []byte) int {
	if len(seg) < 14 || string(seg[:6]) != "Exif\x00\x00" {
		return 0
	}
	t := seg[6:]
	var bo binary.ByteOrder
	switch string(t[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return 0
	}
	off := int(bo.Uint32(t[4:8]))
	if off < 8 || off+2 > len(t) {
		return 0
	}
	n := int(bo.Uint16(t[off : off+2]))
	for i := 0; i < n; i++ {
		e := off + 2 + 12*i
		if e+12 > len(t) {
			return 0
		}
		if bo.Uint16(t[e:e+2]) == 0x0112 {
			if v := int(bo.Uint16(t[e+8 : e+10])); v >= 1 && v <= 8 {
				return v
			}
			return 0
		}
	}
	return 0
}

// swapsAxes reports whether the EXIF orientation swaps width and height (90°/270° rotation).
func swapsAxes(orientation int) bool { return orientation >= 5 && orientation <= 8 }

// applyOrientation returns the image rotated/flipped according to EXIF Orientation.
// Only call on small images (thumbnails) since it iterates per pixel.
func applyOrientation(src *image.RGBA, o int) *image.RGBA {
	if o <= 1 || o > 8 {
		return src
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	if swapsAxes(o) {
		dst = image.NewRGBA(image.Rect(0, 0, h, w))
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var dx, dy int
			switch o {
			case 2: // flip horizontal
				dx, dy = w-1-x, y
			case 3: // rotate 180°
				dx, dy = w-1-x, h-1-y
			case 4: // flip vertical
				dx, dy = x, h-1-y
			case 5: // transpose
				dx, dy = y, x
			case 6: // rotate 90° clockwise
				dx, dy = h-1-y, x
			case 7: // transverse
				dx, dy = h-1-y, w-1-x
			case 8: // rotate 90° counter-clockwise
				dx, dy = y, w-1-x
			}
			dst.SetRGBA(dx, dy, src.RGBAAt(b.Min.X+x, b.Min.Y+y))
		}
	}
	return dst
}

// imageMeta reads the unrotated pixel dimensions and EXIF orientation of an image
// WITHOUT decoding pixels. Resets f back to the start of the file.
func imageMeta(f *os.File) (cfg image.Config, format string, orientation int, err error) {
	cfg, format, err = image.DecodeConfig(f)
	if err != nil {
		return cfg, format, 1, err
	}
	orientation = 1
	if format == "jpeg" {
		if _, err = f.Seek(0, io.SeekStart); err != nil {
			return cfg, format, 1, err
		}
		orientation = jpegOrientation(f)
	}
	_, err = f.Seek(0, io.SeekStart)
	return cfg, format, orientation, err
}
