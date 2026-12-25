package pdftext

import (
	"strings"
	"testing"
)

// Real codes are covered by the invoice renderer tests; this is about documents
// without one, and about lines that cannot belong to one.
func TestFindCode(t *testing.T) {
	t.Parallel()
	const (
		black = "0.000 0.000 0.000 RG\n"
		// The top row and the left column of ten modules.
		frame = "1.00 w\n" + black + "10.00 699.50 m 20.00 699.50 l S\n10.50 690.00 m 10.50 700.00 l S\n"
	)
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
