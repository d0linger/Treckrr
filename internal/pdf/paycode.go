package pdf

import (
	"github.com/signintech/gopdf"
	"rsc.io/qr"
)

// payCodeSize is the side of a printed payment code in points (30 mm), without
// the blank margin of four modules that a scanner needs around it.
const payCodeSize = 85.0

// drawPayCode prints text as a QR code with its top left corner at (x, y), in
// the error correction level that EPC069-12 asks for.
//
// The modules are lines as wide as a module. Viewers show those most exactly on
// a screen, where people scan them too: small rectangles grow to whole pixels,
// and an image blurs. Rows and columns are both drawn, because rows alone leave
// a light stripe wherever two of them only share an edge.
func drawPayCode(pdf *gopdf.GoPdf, text string, x, y float64) error {
	code, err := qr.Encode(text, qr.M)
	if err != nil {
		return err
	}
	module := payCodeSize / float64(code.Size)
	pdf.SetLineWidth(module)
	pdf.SetStrokeColor(0, 0, 0)
	for line := range code.Size {
		middle := (float64(line) + 0.5) * module
		darkRuns(code.Size, func(i int) bool { return code.Black(i, line) }, func(start, end int) {
			pdf.Line(x+float64(start)*module, y+middle, x+float64(end)*module, y+middle)
		})
		darkRuns(code.Size, func(i int) bool { return code.Black(line, i) }, func(start, end int) {
			pdf.Line(x+middle, y+float64(start)*module, x+middle, y+float64(end)*module)
		})
	}
	pdf.SetLineWidth(0.6)
	pdf.SetStrokeColor(120, 120, 120) // reset to the neutral table stroke
	return nil
}

// darkRuns calls draw for every run of dark modules in a line of n modules.
func darkRuns(n int, dark func(i int) bool, draw func(start, end int)) {
	for i := 0; i < n; i++ {
		start := i
		for i < n && dark(i) {
			i++
		}
		if i > start {
			draw(start, i)
		}
	}
}
