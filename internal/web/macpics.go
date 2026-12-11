package web

import (
	"embed"
	"html/template"
	"regexp"
	"strings"
)

// The pictures of Macs, one SVG per look (macpics/pro-14.svg). Each draws
// its own colours, save one part marked class="lit" (the screen, or a
// desktop's front light) in currentColor, which a card sets to its Mac's
// state.
//
//go:embed macpics/*.svg
var macPicFiles embed.FS

var svgOpen = regexp.MustCompile(`(?s)^\s*<svg\b[^>]*>`)

// macPicSymbol is a picture as a <symbol>, for <use href="#macpic-ID">;
// "mac-" is a card's, named after its Mac.
func macPicSymbol(id string) (string, bool) {
	raw, err := macPicFiles.ReadFile("macpics/" + id + ".svg")
	if err != nil {
		return "", false
	}
	body := svgOpen.ReplaceAllString(string(raw), "")
	body = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(body), "</svg>"))
	return `<symbol id="macpic-` + id + `" viewBox="0 0 160 110">` + body + `</symbol>`, true
}

// MacPics is the hidden SVG that holds the pictures ids, each once, for the
// cards that show them. It is not display:none, which would hide the
// pictures' gradients from the cards too.
func MacPics(ids []string) template.HTML {
	var b strings.Builder
	b.WriteString(`<svg class="mac-pics" aria-hidden="true" focusable="false">`)
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		if symbol, ok := macPicSymbol(id); ok {
			b.WriteString(symbol)
		}
	}
	b.WriteString(`</svg>`)
	return template.HTML(b.String())
}
