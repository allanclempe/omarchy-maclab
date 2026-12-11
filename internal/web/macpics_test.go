package web

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"
)

// The pictures go into pages whose content security policy allows no
// inline style or script, and sit many to a page: each must keep to that.
func TestMacPicsKeepToThePolicy(t *testing.T) {
	files, err := fs.Glob(macPicFiles, "macpics/*.svg")
	if err != nil || len(files) == 0 {
		t.Fatalf("no pictures: %v", err)
	}
	ids := regexp.MustCompile(`\bid="([^"]+)"`)
	for _, f := range files {
		raw, _ := macPicFiles.ReadFile(f)
		svg := string(raw)
		name := strings.TrimSuffix(strings.TrimPrefix(f, "macpics/"), ".svg")
		if n := strings.Count(svg, `class="lit"`); n != 1 {
			t.Errorf("%s: %d parts marked lit, want 1", f, n)
		}
		if !strings.Contains(svg, `viewBox="0 0 160 110"`) {
			t.Errorf("%s: viewBox is not 0 0 160 110", f)
		}
		for _, banned := range []string{"style", "<script", "<image", "<foreignObject", "href=\"http", "url(http", "<text", "filter=", "on"} {
			if banned == "on" {
				if regexp.MustCompile(`\son[a-z]+=`).MatchString(svg) {
					t.Errorf("%s: has an event handler", f)
				}
				continue
			}
			if strings.Contains(svg, banned) {
				t.Errorf("%s: has %q", f, banned)
			}
		}
		for _, m := range ids.FindAllStringSubmatch(svg, -1) {
			if !strings.HasPrefix(m[1], "three-"+name+"-") {
				t.Errorf("%s: id %q is not prefixed three-%s-", f, m[1], name)
			}
		}
		if len(raw) > 8<<10 {
			t.Errorf("%s: %d bytes, over 8 KB", f, len(raw))
		}
	}
}

func TestMacPicsHoldEachOnce(t *testing.T) {
	got := string(MacPics([]string{"pro-14", "studio", "pro-14", "nonesuch"}))
	if strings.Count(got, `<symbol id="macpic-pro-14"`) != 1 || strings.Count(got, `<symbol id="macpic-studio"`) != 1 {
		t.Errorf("symbols: %s", got[:min(len(got), 300)])
	}
	if strings.Contains(got, "nonesuch") || strings.Contains(got, "<svg xmlns") {
		t.Error("an unknown picture or a nested svg made it in")
	}
}
