package reports

import (
	"sort"
	"strconv"
	"strings"
)

// Chip is a board's Apple chip as Apple names it ("M2 Pro"): its
// generation ("M2"), its rank among the generation's chips (0 the plain
// one, then Pro, Max, Ultra) and the row of Macs it is shown in ("M2", or
// "Neo (A18 Pro)" for a chip outside the M series).
type Chip struct {
	Generation, Name string
	Rank             int
	Row              string
}

// chipRanks are the words after a generation, by rank.
var chipRanks = []string{"", "Pro", "Max", "Ultra"}

// UltraRank is the rank of a generation's Ultra.
const UltraRank = 3

// BoardChip is board's Chip, or false for a board the catalogue lacks. The
// catalogue keys chips by generation ("m2-pro-max-ultra", named "M2
// Pro/Max/Ultra"), so a SoC's place in its generation's list picks its name.
func (c *Catalogue) BoardChip(board string) (Chip, bool) {
	soc, _ := member(c.Boards(), board, "soc").(string)
	key := c.ChipForSoC(soc)
	if board == "" || key == "" {
		return Chip{}, false
	}
	parts := strings.Split(c.ChipName(key), "/")
	gen, first, _ := strings.Cut(parts[0], " ")
	words := first
	if len(parts) > 1 {
		socs, _ := member(c.Chips(), key, "socs").([]any)
		for i, known := range socs {
			if known == soc && i > 0 && i < len(parts) {
				words = parts[i]
			}
		}
	}
	chip := Chip{Generation: gen, Name: strings.TrimSpace(gen + " " + words), Rank: rankOf(words), Row: gen}
	if !inMSeries(gen) {
		chip.Row = c.otherRow(key, chip.Name)
	}
	return chip, true
}

func rankOf(words string) int {
	for i, known := range chipRanks {
		if words == known {
			return i
		}
	}
	return 0
}

func inMSeries(gen string) bool {
	_, err := strconv.Atoi(strings.TrimPrefix(gen, "M"))
	return strings.HasPrefix(gen, "M") && err == nil
}

// otherRow names the row of a chip outside the M series by the Mac it is
// in: "Neo (A18 Pro)" from the lineup "MacBook Neo (2026)".
func (c *Catalogue) otherRow(key, name string) string {
	boards := c.Boards()
	for _, board := range boards.keys {
		if chip, _ := member(boards, board, "chip").(string); chip != key {
			continue
		}
		lineup, _ := member(boards, board, "lineup").(string)
		lineup, _, _ = strings.Cut(lineup, " (")
		lineup = strings.TrimPrefix(strings.TrimPrefix(lineup, "MacBook "), "Mac ")
		if lineup != "" {
			return lineup + " (" + name + ")"
		}
	}
	return name
}

// ChipRow is a row of Macs: an M generation's four Chips (Slots, by rank,
// and Made, whether the catalogue has a board with each), or one chip
// outside the M series in the slot of its rank.
type ChipRow struct {
	Row   string
	M     bool
	Slots [4]string
	Made  [4]bool
}

// ChipRows are the rows of every Chip the catalogue's boards have: the M
// generations oldest first, then the others.
func (c *Catalogue) ChipRows() []ChipRow {
	byRow := map[string]*ChipRow{}
	var rows []*ChipRow
	boards := c.Boards()
	if boards == nil {
		return nil
	}
	for _, board := range boards.keys {
		chip, ok := c.BoardChip(board)
		if !ok {
			continue
		}
		r := byRow[chip.Row]
		if r == nil {
			r = &ChipRow{Row: chip.Row, M: inMSeries(chip.Generation)}
			if r.M {
				for i, words := range chipRanks {
					r.Slots[i] = strings.TrimSpace(chip.Generation + " " + words)
				}
			}
			byRow[chip.Row] = r
			rows = append(rows, r)
		}
		r.Slots[chip.Rank], r.Made[chip.Rank] = chip.Name, true
	}
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.M != b.M {
			return a.M
		}
		if a.M {
			return generationNumber(a.Row) < generationNumber(b.Row)
		}
		return false
	})
	out := make([]ChipRow, len(rows))
	for i, r := range rows {
		out[i] = *r
	}
	return out
}

func generationNumber(gen string) int {
	n, _ := strconv.Atoi(strings.TrimPrefix(gen, "M"))
	return n
}

// Pictures are the pictures of Macs, one per model whose look differs,
// and "unknown" for a board the catalogue lacks.
var Pictures = []string{"air-m1", "air-13", "air-15", "pro-13", "pro-14", "pro-16", "neo", "mini-flat", "mini-cube", "studio", "pro-tower", "imac", "unknown"}

// BoardPicture is the picture of a Mac of board, read from the board's
// name in the catalogue ("MacBook Pro (16-inch, M1 Max, 2021)").
func (c *Catalogue) BoardPicture(board string) string {
	name, _ := member(c.Boards(), board, "name").(string)
	has := func(prefix string) bool { return strings.HasPrefix(name, prefix) }
	switch {
	case board == "" || name == "":
		return "unknown"
	case has("MacBook Neo"):
		return "neo"
	case has("MacBook Air (M1"):
		return "air-m1"
	case has("MacBook Air (15-inch"):
		return "air-15"
	case has("MacBook Air"):
		return "air-13"
	case has("MacBook Pro (13-inch"):
		return "pro-13"
	case has("MacBook Pro (16-inch"):
		return "pro-16"
	case has("MacBook Pro"):
		return "pro-14"
	case has("Mac mini"):
		// The 2024 Mac mini is the small one; the ones before are flat.
		if strings.HasSuffix(name, ", 2020)") || strings.HasSuffix(name, ", 2023)") {
			return "mini-flat"
		}
		return "mini-cube"
	case has("Mac Studio"):
		return "studio"
	case has("Mac Pro"):
		return "pro-tower"
	case has("iMac"):
		return "imac"
	}
	return "unknown"
}
