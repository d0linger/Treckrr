package server

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"testing"
)

// exifSegment is the APP1 segment of a camera that stored its picture the given
// way: an unrelated tag, then the orientation.
func exifSegment(order binary.AppendByteOrder, orientation uint16) []byte {
	tiff := []byte("II*\x00")
	if order == binary.AppendByteOrder(binary.BigEndian) {
		tiff = []byte("MM\x00*")
	}
	tiff = order.AppendUint32(tiff, 8) // offset of the first directory
	tiff = order.AppendUint16(tiff, 2) // its entries: tag, type, count, value
	for _, tag := range [][2]uint16{{0x0103, 6}, {0x0112, orientation}} {
		tiff = order.AppendUint16(tiff, tag[0])
		tiff = order.AppendUint16(tiff, 3)
		tiff = order.AppendUint32(tiff, 1)
		tiff = order.AppendUint16(tiff, tag[1])
		tiff = order.AppendUint16(tiff, 0)
	}
	return append([]byte("Exif\x00\x00"), order.AppendUint32(tiff, 0)...)
}

// photoWith is a JPEG of 48 × 32 px with one color per quarter: red and green on
// top, blue and white below. segment is its APP1 segment, if any.
func photoWith(t *testing.T, segment []byte) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 48, 32))
	for i, c := range []color.RGBA{{R: 255, A: 255}, {G: 255, A: 255}, {B: 255, A: 255}, {R: 255, G: 255, B: 255, A: 255}} {
		corner := image.Pt(24*(i%2), 16*(i/2))
		draw.Draw(img, image.Rectangle{Min: corner, Max: corner.Add(image.Pt(24, 16))}, image.NewUniform(c), image.Point{}, draw.Src)
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	if segment == nil {
		return buf.Bytes()
	}
	out := append([]byte{0xff, 0xd8, 0xff, 0xe1}, binary.BigEndian.AppendUint16(nil, uint16(len(segment)+2))...)
	return append(append(out, segment...), buf.Bytes()[2:]...)
}

// corners processes a photo and names the size and the colors of its corners:
// top left, top right, bottom left, bottom right.
func corners(t *testing.T, raw []byte) (size image.Point, colors string) {
	t.Helper()
	out, err := processPhoto(raw)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(out, []byte("Exif")) {
		t.Error("the stored photo still has its metadata")
	}
	img, err := jpeg.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	size = img.Bounds().Size()
	for _, p := range []image.Point{{4, 4}, {size.X - 5, 4}, {4, size.Y - 5}, {size.X - 5, size.Y - 5}} {
		r, g, b, _ := img.At(p.X, p.Y).RGBA()
		switch high := [3]bool{r > 0x8000, g > 0x8000, b > 0x8000}; high {
		case [3]bool{true, false, false}:
			colors += "R"
		case [3]bool{false, true, false}:
			colors += "G"
		case [3]bool{false, false, true}:
			colors += "B"
		case [3]bool{true, true, true}:
			colors += "W"
		default:
			colors += "?"
		}
	}
	return size, colors
}

// TestProcessPhotoUpright: a phone stores a portrait photo sideways and notes
// that in the metadata. Those are removed, so the pixels have to be turned.
func TestProcessPhotoUpright(t *testing.T) {
	landscape, portrait := image.Pt(48, 32), image.Pt(32, 48)
	for orientation, want := range []struct {
		size   image.Point
		colors string
	}{
		0: {landscape, "RGBW"}, // not a valid value
		1: {landscape, "RGBW"},
		2: {landscape, "GRWB"}, // mirrored
		3: {landscape, "WBGR"}, // upside down
		4: {landscape, "BWRG"},
		5: {portrait, "RBGW"},
		6: {portrait, "BRWG"}, // to be turned clockwise
		7: {portrait, "WGBR"},
		8: {portrait, "GWRB"}, // to be turned counterclockwise
		9: {landscape, "RGBW"},
	} {
		for _, order := range []binary.AppendByteOrder{binary.LittleEndian, binary.BigEndian} {
			size, colors := corners(t, photoWith(t, exifSegment(order, uint16(orientation))))
			if size != want.size || colors != want.colors {
				t.Errorf("orientation %d, %v: photo is %v %s, want %v %s", orientation, order, size, colors, want.size, want.colors)
			}
		}
	}
}

// TestProcessPhotoBrokenMetadata: metadata that cannot be read leave the photo
// as it is stored.
func TestProcessPhotoBrokenMetadata(t *testing.T) {
	valid := exifSegment(binary.BigEndian, 6)
	broken := map[string][]byte{
		"none":              nil,
		"not EXIF":          []byte("http://ns.adobe.com/xap/1.0/\x00"),
		"unknown order":     append([]byte("Exif\x00\x00XX"), valid[8:]...),
		"directory outside": append([]byte("Exif\x00\x00MM\x00*\xff\xff\xff\xff"), valid[14:]...),
	}
	other := bytes.Clone(valid)
	other[31] = 4 // a 32-bit number
	broken["other type"] = other
	for _, values := range []byte{0, 2} {
		counted := bytes.Clone(valid)
		counted[35] = values
		broken[itoa(int(values))+" values"] = counted
	}
	for n := range 40 { // up to the end of the orientation entry
		broken["cut after "+itoa(n)] = valid[:n]
	}
	for name, segment := range broken {
		if size, colors := corners(t, photoWith(t, segment)); size != image.Pt(48, 32) || colors != "RGBW" {
			t.Errorf("%s: photo is %v %s, want it unchanged", name, size, colors)
		}
	}
}
