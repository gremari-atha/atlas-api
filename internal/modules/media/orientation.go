package media

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
)

// imageOrientation reads the bounded EXIF scalar from supported containers.
// Malformed optional metadata defaults to1; none is copied to the output.
func imageOrientation(data []byte, format string) int {
	switch format {
	case "jpeg":
		return jpegOrientation(data)
	case "png":
		for offset := 8; offset+12 <= len(data); {
			length := uint64(binary.BigEndian.Uint32(data[offset:]))
			end := uint64(offset) + 12 + length
			if end > uint64(len(data)) {
				return 1
			}
			if string(data[offset+4:offset+8]) == "eXIf" {
				return tiffOrientation(data[offset+8 : int(end)-4])
			}
			offset = int(end)
		}
	case "webp":
		for offset := 12; offset+8 <= len(data); {
			length := uint64(binary.LittleEndian.Uint32(data[offset+4:]))
			end := uint64(offset) + 8 + length
			if end > uint64(len(data)) {
				return 1
			}
			if string(data[offset:offset+4]) == "EXIF" {
				return tiffOrientation(bytes.TrimPrefix(data[offset+8:int(end)], []byte("Exif\x00\x00")))
			}
			offset = int(end + (length % 2))
		}
	}
	return 1
}

func tiffOrientation(tiff []byte) int {
	if len(tiff) < 8 {
		return 1
	}
	var order binary.ByteOrder
	if bytes.Equal(tiff[:2], []byte("II")) {
		order = binary.LittleEndian
	} else if bytes.Equal(tiff[:2], []byte("MM")) {
		order = binary.BigEndian
	} else {
		return 1
	}
	if order.Uint16(tiff[2:]) != 42 {
		return 1
	}
	ifd := uint64(order.Uint32(tiff[4:]))
	if ifd+2 > uint64(len(tiff)) {
		return 1
	}
	count := int(order.Uint16(tiff[ifd:]))
	for i := 0; i < count; i++ {
		start := ifd + 2 + uint64(i)*12
		if start+12 > uint64(len(tiff)) {
			return 1
		}
		entry := tiff[start : start+12]
		if order.Uint16(entry) == 0x112 && order.Uint16(entry[2:]) == 3 && order.Uint32(entry[4:]) == 1 {
			value := int(order.Uint16(entry[8:]))
			if value >= 1 && value <= 8 {
				return value
			}
			return 1
		}
	}
	return 1
}

func jpegOrientation(data []byte) int {
	if len(data) < 2 || data[0] != 0xff || data[1] != 0xd8 {
		return 1
	}
	for offset := 2; offset+4 <= len(data); {
		if data[offset] != 0xff {
			return 1
		}
		// JPEG permits padding FF bytes and stand-alone TEM/restart markers.
		if data[offset+1] == 0xff {
			offset++
			continue
		}
		marker := data[offset+1]
		if marker == 0xda || marker == 0xd9 {
			return 1
		}
		if marker == 0x01 || (marker >= 0xd0 && marker <= 0xd7) {
			offset += 2
			continue
		}
		length := int(binary.BigEndian.Uint16(data[offset+2:]))
		if length < 2 || offset+2+length > len(data) {
			return 1
		}
		payload := data[offset+4 : offset+2+length]
		if marker == 0xe1 && len(payload) >= 14 && bytes.Equal(payload[:6], []byte("Exif\x00\x00")) {
			return tiffOrientation(payload[6:])
		}
		offset += 2 + length
	}
	return 1
}

// orientedImage is a view: avoid allocating a second full20MP source buffer.
type orientedImage struct {
	image.Image
	orientation int
}

func (o orientedImage) ColorModel() color.Model { return o.Image.ColorModel() }
func (o orientedImage) Bounds() image.Rectangle {
	b := o.Image.Bounds()
	if o.orientation >= 5 {
		return image.Rect(0, 0, b.Dy(), b.Dx())
	}
	return image.Rect(0, 0, b.Dx(), b.Dy())
}
func (o orientedImage) Opaque() bool {
	v, ok := o.Image.(interface{ Opaque() bool })
	return ok && v.Opaque()
}
func (o orientedImage) At(x, y int) color.Color {
	b := o.Image.Bounds()
	w, h := b.Dx(), b.Dy()
	switch o.orientation {
	case 2:
		x = w - 1 - x
	case 3:
		x, y = w-1-x, h-1-y
	case 4:
		y = h - 1 - y
	case 5:
		x, y = y, x
	case 6:
		x, y = y, h-1-x
	case 7:
		x, y = w-1-y, h-1-x
	case 8:
		x, y = w-1-y, x
	}
	return o.Image.At(x+b.Min.X, y+b.Min.Y)
}
