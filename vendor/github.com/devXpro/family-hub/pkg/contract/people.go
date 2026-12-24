package contract

import "hash/fnv"

// PaletteColor is one colour of PeoplePalette: the hex the apps draw in the light and in the dark appearance.
type PaletteColor struct {
	Name  string `json:"name"`
	Light string `json:"light"`
	Dark  string `json:"dark"`
	// DarkSolid is the muted solid colour of a person's circle (a row's pill, a page's chip, a people option) in the
	// dark appearance, under a white initial; the light appearance fills the circle with Light. Monograms (TabLead)
	// keep Light and Dark, tinted.
	DarkSolid string `json:"dark_solid"`
}

// PeoplePalette are the colours of the people on a row (TabPerson), in order. A person's colour is the hub's family
// order (TabPerson.Color, FamilyColorIndex) when the hub sets one, else chosen by their id (PersonColor), so it is the
// same on every screen, on the web and in the iPhone app. The web app and the iPhone app each hard-code this list, and
// their tests check it against docs/snippets/people-palette.json, written from it.
var PeoplePalette = []PaletteColor{
	{Name: "blue", Light: "#007AFF", Dark: "#0A84FF", DarkSolid: "#2F6FC4"},
	{Name: "purple", Light: "#AF52DE", Dark: "#BF5AF2", DarkSolid: "#7F57AD"},
	{Name: "orange", Light: "#FF9500", Dark: "#FF9F0A", DarkSolid: "#C7862E"},
	{Name: "pink", Light: "#FF2D55", Dark: "#FF375F", DarkSolid: "#C24E68"},
	{Name: "teal", Light: "#30B0C7", Dark: "#40C8E0", DarkSolid: "#2A8698"},
	{Name: "green", Light: "#34C759", Dark: "#30D158", DarkSolid: "#3E9E5C"},
	{Name: "indigo", Light: "#5856D6", Dark: "#5E5CE6", DarkSolid: "#5B5AB8"},
	{Name: "brown", Light: "#A2845E", Dark: "#AC8E68", DarkSolid: "#8C7458"},
}

// FamilyColorOrder is the order in which the hub hands PeoplePalette indexes to a family's people: purple, teal,
// orange, pink, green, blue, indigo, brown.
var FamilyColorOrder = []int{1, 4, 2, 3, 5, 0, 6, 7}

// FamilyColorIndex is the PeoplePalette index of the person at position i (from 0) of the family's order, the
// creator first: FamilyColorOrder[i % 8]. A negative i (not in the family) gives -1.
func FamilyColorIndex(i int) int {
	if i < 0 {
		return -1
	}
	return FamilyColorOrder[i%len(FamilyColorOrder)]
}

// PersonColorIndex is the index in PeoplePalette of the person with id: the FNV-1a 32-bit hash of the UTF-8 bytes of
// id (offset 0x811c9dc5, prime 0x01000193), modulo len(PeoplePalette).
func PersonColorIndex(id string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(id))
	return int(h.Sum32() % uint32(len(PeoplePalette))) //nolint:gosec // the palette has 8 entries
}

// PersonColor is the colour of the person with id: PeoplePalette[PersonColorIndex(id)].
func PersonColor(id string) PaletteColor { return PeoplePalette[PersonColorIndex(id)] }
