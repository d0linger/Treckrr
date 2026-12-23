package web

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestDrawerGroupsStayOpenForTheirPages: a menu group opens on each page it
// lists, so the marked entry is visible.
func TestDrawerGroupsStayOpenForTheirPages(t *testing.T) {
	layout, err := os.ReadFile("templates/layout.html")
	if err != nil {
		t.Fatal(err)
	}
	active := regexp.MustCompile(`eq \.Active "([a-z_]+)"`)
	groups := strings.Split(string(layout), `<details class="drawer__group" `)[1:]
	if len(groups) == 0 {
		t.Fatal("no menu groups found")
	}
	for _, group := range groups {
		group, _, _ = strings.Cut(group, "</details>")
		condition, items, _ := strings.Cut(group, "<summary")
		for _, page := range active.FindAllStringSubmatch(items, -1) {
			if !strings.Contains(condition, page[0]) {
				t.Errorf("the group of page %q stays closed on it", page[1])
			}
		}
	}
}
