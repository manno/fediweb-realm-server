// Package nickname gives anonymous visitors a stable, friendly pseudonym ("Velvet Finch")
// derived from their visitor URI. It matches nickname() in fediweb-realm-viewer/src/describe.js
// (same word lists, same FNV-1a hash), so the viewer and the realm's summaries agree.
package nickname

import "strings"

var adj = []string{"amber", "brisk", "calm", "dusky", "eager", "fern", "gentle", "hazel", "ivory", "jolly", "keen", "lucky",
	"mossy", "nimble", "opal", "quiet", "rosy", "sunny", "tidal", "velvet", "willow", "zesty"}
var noun = []string{"otter", "heron", "fox", "moth", "wren", "newt", "hare", "finch", "badger", "crab", "owl", "seal",
	"lynx", "stoat", "swift", "toad", "vole", "gull", "mole", "kite"}

// hash is 32-bit FNV-1a over UTF-16 code units, like the viewer's JS.
func hash(s string) uint32 {
	h := uint32(2166136261)
	for _, r := range s {
		if r >= 0x10000 { // surrogate pair, as JS sees it
			r -= 0x10000
			for _, u := range []rune{0xD800 + (r >> 10), 0xDC00 + (r & 0x3FF)} {
				h = (h ^ uint32(u)) * 16777619
			}
			continue
		}
		h = (h ^ uint32(r)) * 16777619
	}
	return h
}

// Of returns the pseudonym for a visitor URI, e.g. "Mossy Heron".
func Of(visitor string) string {
	h := hash(visitor)
	return title(adj[h%uint32(len(adj))]) + " " + title(noun[(h>>8)%uint32(len(noun))])
}

func title(w string) string { return strings.ToUpper(w[:1]) + w[1:] }
