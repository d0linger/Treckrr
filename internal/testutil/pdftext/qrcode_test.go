package pdftext

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"rsc.io/qr"
)

const black = "0.000 0.000 0.000 RG\n"

// TestCodeSays draws a code and then damages it: one dark module more or less is
// another code, also outside its square.
func TestCodeSays(t *testing.T) {
	t.Parallel()
	const text = "Zahlung"
	code, err := qr.Encode(text, qr.M)
	if err != nil {
		t.Fatal(err)
	}
	last := code.Size - 1 // the bottom left corner is dark, the bottom right one light
	for _, tc := range []struct {
		name    string
		flipped [][2]int // row, column
		want    bool
	}{
		{name: "as drawn", want: true},
		{name: "one less", flipped: [][2]int{{last, 0}}},
		{name: "one more inside", flipped: [][2]int{{last, last}}},
		{name: "one more below", flipped: [][2]int{{last + 1, 0}}},
		{name: "one more above", flipped: [][2]int{{-1, 0}}},
		{name: "one more on the right", flipped: [][2]int{{0, last + 1}}},
		{name: "one more on the left", flipped: [][2]int{{0, -1}}},
	} {
		var ops strings.Builder
		ops.WriteString("2.00 w\n" + black)
		for row := -1; row <= code.Size; row++ {
			for column := -1; column <= code.Size; column++ {
				if code.Black(column, row) != slices.Contains(tc.flipped, [2]int{row, column}) {
					x, y := 100+2*column, 700-2*row
					fmt.Fprintf(&ops, "%d.00 %d.00 m %d.00 %d.00 l S\n%d.00 %d.00 m %d.00 %d.00 l S\n", x, y-1, x+2, y-1, x+1, y, x+1, y-2)
				}
			}
		}
		pages := strings.SplitAfter(string(fixturePDF(t, false)), "ET\n")
		found, err := FindCode([]byte(pages[0] + ops.String() + pages[1] + pages[2]))
		if err != nil || found == nil {
			t.Fatalf("%s: %v, error %v", tc.name, found, err)
		}
		if got := found.Says(text); got != tc.want {
			t.Errorf("%s: says the text: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Real codes are covered by the invoice renderer tests; this is about documents
// without one, and about lines that cannot belong to one.
func TestFindCode(t *testing.T) {
	t.Parallel()
	// The top row and the left column of ten modules.
	const frame = "1.00 w\n" + black + "10.00 699.50 m 20.00 699.50 l S\n10.50 690.00 m 10.50 700.00 l S\n"
	for _, tc := range []struct {
		name, first, second string // drawing operations on the two pages
		size                int
		err                 string
	}{
		{name: "text only"},
		{name: "grey lines", first: strings.Replace(frame, black, "0.471 0.471 0.471 RG\n", 1)},
		{name: "first page", first: frame, size: 10},
		{name: "second page", second: frame, size: 10},
		{name: "both pages", first: frame, second: frame, err: "no part of the code"},
		{name: "two widths", first: frame + "2.00 w\n10.00 695.00 m 20.00 695.00 l S\n", err: "no part of the code"},
		{name: "off the grid", first: frame + "10.00 695.30 m 20.00 695.30 l S\n", err: "off the grid"},
		{name: "no numbers", first: frame + "x y m 20.00 695.50 l S\n", err: "drawing operation"},
	} {
		pages := strings.SplitAfter(string(fixturePDF(t, false)), "ET\n")
		code, err := FindCode([]byte(pages[0] + tc.first + pages[1] + tc.second + pages[2]))
		switch {
		case tc.err != "":
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: %v, error %v; want an error about %q", tc.name, code, err, tc.err)
			}
		case err != nil || (code != nil) != (tc.size > 0) || (code != nil && code.Size != tc.size):
			t.Errorf("%s: %v, error %v; want %d modules", tc.name, code, err, tc.size)
		}
	}
	if code, err := FindCode([]byte("not a PDF")); code != nil || err == nil {
		t.Errorf("not a PDF: %v, error %v; want an error", code, err)
	}
}
