package pdftext

import (
	"fmt"
	"maps"
	"math"
	"strings"

	"rsc.io/qr"
)

// Code is the QR code of a document: its page and its outline in points, where Y
// is measured from the bottom of the page as in Run.
type Code struct {
	Page                     int
	Left, Bottom, Right, Top float64
	Size                     int // modules on a side
	dark                     map[[2]int]bool
}

func (c *Code) String() string {
	return fmt.Sprintf("code of %d modules on page %d, x %.2f to %.2f, y %.2f to %.2f", c.Size, c.Page, c.Left, c.Right, c.Bottom, c.Top)
}

// Says reports whether the code is exactly text: the same dark modules, and no
// other anywhere around it.
func (c *Code) Says(text string) bool {
	want, err := qr.Encode(text, qr.M)
	if err != nil {
		return false
	}
	dark := map[[2]int]bool{}
	for row := range want.Size {
		for column := range want.Size {
			if want.Black(column, row) {
				dark[[2]int{row, column}] = true
			}
		}
	}
	return maps.Equal(dark, c.dark)
}

// FindCode returns the QR code of a document, or nil if it has none. Our
// renderers draw a code with black lines as wide as a module and use black lines
// for nothing else, so one that does not fit the grid of the code is an error.
func FindCode(data []byte) (*Code, error) {
	_, pages, err := parse(data)
	if err != nil {
		return nil, err
	}
	var code *Code
	var lines [][4]float64 // left, bottom, right, top
	module := 0.0
	for i, stream := range pages {
		width, black := 1.0, true // as every page starts
		for _, op := range strings.Split(string(stream), "\n") {
			var l [4]float64
			switch {
			case strings.HasSuffix(op, " w"):
				_, err = fmt.Sscanf(op, "%f w", &width)
			case strings.HasSuffix(op, " RG"):
				black = op == "0.000 0.000 0.000 RG"
			case black && strings.HasSuffix(op, " l S"):
				_, err = fmt.Sscanf(op, "%f %f m %f %f l S", &l[0], &l[1], &l[2], &l[3])
				l = [4]float64{min(l[0], l[2]), min(l[1], l[3]), max(l[0], l[2]), max(l[1], l[3])}
				if code == nil {
					module, code = width, &Code{Page: i + 1, Left: l[0], Bottom: l[1], Right: l[2], Top: l[3]}
				}
				if code.Page != i+1 || module != width {
					return nil, fmt.Errorf("pdftext: black line on page %d is no part of the code: %q", i+1, op)
				}
				code.Left, code.Bottom = min(code.Left, l[0]), min(code.Bottom, l[1])
				code.Right, code.Top = max(code.Right, l[2]), max(code.Top, l[3])
				lines = append(lines, l)
			}
			if err != nil {
				return nil, fmt.Errorf("pdftext: drawing operation %q: %w", op, err)
			}
		}
	}
	if code == nil {
		return nil, nil
	}
	side := code.Right - code.Left
	code.Size = int(math.Round(side / module))
	module = side / float64(code.Size) // the document rounds it to 0.01
	code.dark = map[[2]int]bool{}
	for _, l := range lines {
		// In modules from the top left corner. A line runs through the middle of its
		// row or column.
		left, top, right, bottom := (l[0]-code.Left)/module, (code.Top-l[3])/module, (l[2]-code.Left)/module, (code.Top-l[1])/module
		if l[1] == l[3] {
			top, bottom = top-0.5, bottom+0.5
		} else {
			left, right = left-0.5, right+0.5
		}
		for _, edge := range []float64{left, top, right, bottom} {
			if math.Abs(edge-math.Round(edge)) > 0.02 {
				return nil, fmt.Errorf("pdftext: black line %.2f is off the grid of the code", l)
			}
		}
		for row := int(math.Round(top)); row < int(math.Round(bottom)); row++ {
			for column := int(math.Round(left)); column < int(math.Round(right)); column++ {
				code.dark[[2]int{row, column}] = true
			}
		}
	}
	return code, nil
}
