package search

import (
	"regexp"
	"strings"

	"git.catkin.dev/tauraamui/tsv"
	"git.catkin.dev/tauraamui/tsv/zone"
)

// Understood is what Understand made of a description: where and how
// (a zone and a rule), what kind of object, and the words left for the
// image–text model. A field it found nothing for is empty.
type Understood struct {
	Zone string   `json:"zone,omitempty"` // as the zone is named
	How  zone.How `json:"how,omitempty"`
	Kind tsv.Kind `json:"-"`
	Text string   `json:"text"` // the description without the zone phrase
}

// The words in front of a zone's name that say how the object relates to
// it. A preposition after a verb of staying ("parked on") means staying.
var (
	crossWords = words("across", "through", "over", "crossing", "crossed", "crosses", "cross")
	enterWords = words("into", "onto", "entering", "entered", "enters", "arriving", "arrived", "arrives")
	inWords    = words("on", "in", "at", "inside", "within")
	stayVerbs  = words("waiting", "waited", "loitering", "lingering", "parked", "parking", "standing", "stood", "sitting", "sat", "staying", "stayed", "idling")
	dets       = words("the", "my", "our", "a", "this", "that")
	// Two-word prepositions are joined into one word first.
	joins = strings.NewReplacer("on to ", "onto ", "in to ", "into ", "came into ", "into ", "coming into ", "into ",
		"walked into ", "into ", "hanging around ", "loitering at ")

	kindWords = map[string]tsv.Kind{}
	tokenRE   = regexp.MustCompile(`[\p{L}\p{N}']+`)
)

func init() {
	for k, ws := range map[tsv.Kind][]string{
		tsv.KindPerson:  {"person", "people", "someone", "somebody", "man", "men", "woman", "women", "child", "children", "kid", "kids", "boy", "girl", "postman", "courier", "pedestrian", "jogger", "runner", "neighbour", "neighbor"},
		tsv.KindVehicle: {"car", "cars", "van", "vans", "truck", "trucks", "lorry", "lorries", "vehicle", "vehicles", "bus", "taxi", "motorbike", "motorcycle", "scooter", "bicycle", "bike", "cyclist"},
		tsv.KindAnimal:  {"dog", "dogs", "cat", "cats", "fox", "foxes", "bird", "birds", "animal", "animals", "pet", "squirrel", "hedgehog", "deer", "badger"},
	} {
		for _, w := range ws {
			kindWords[w] = k
		}
	}
}

func words(ws ...string) map[string]bool {
	m := map[string]bool{}
	for _, w := range ws {
		m[w] = true
	}
	return m
}

// Understand reads a description for a zone (one of names, as a phrase
// like "across my drive" or "parked on the road") and the kind of object
// it is about. A zone is named in full, or by the last words of its name
// if no other zone ends the same way ("drive" for "front drive"). The
// zone phrase is cut from the text; kind words stay, since they help the
// model. With no zone phrase, Zone and How are empty and Text is the
// description.
func Understand(text string, names []string) Understood {
	u := Understood{Text: strings.TrimSpace(text)}
	toks := tokenRE.FindAllString(strings.ToLower(joins.Replace(strings.ToLower(text)+" ")), -1)
	u.Kind = kindOf(toks)

	// Find the first zone named; longest match first, so "front drive"
	// beats "drive".
	type alias struct {
		name string
		toks []string
	}
	var aliases []alias
	ends := map[string]int{} // how many zones a suffix could mean
	for _, n := range names {
		nt := tokenRE.FindAllString(strings.ToLower(n), -1)
		for i := range nt {
			ends[strings.Join(nt[i:], " ")]++
		}
	}
	for _, n := range names {
		nt := tokenRE.FindAllString(strings.ToLower(n), -1)
		for i := range nt {
			suffix := nt[i:]
			if i == 0 || ends[strings.Join(suffix, " ")] == 1 {
				aliases = append(aliases, alias{n, suffix})
			}
		}
	}
	for at := 0; at < len(toks); at++ {
		var best *alias
		for i, a := range aliases {
			if at+len(a.toks) <= len(toks) && eq(toks[at:at+len(a.toks)], a.toks) && (best == nil || len(a.toks) > len(best.toks)) {
				best = &aliases[i]
			}
		}
		if best == nil {
			continue
		}
		// Walk back over a determiner, a preposition and a verb of staying.
		start := at
		if start > 0 && dets[toks[start-1]] {
			start--
		}
		how := zone.How("")
		if start > 0 {
			w := toks[start-1]
			switch {
			case crossWords[w]:
				how = zone.Cross
			case enterWords[w]:
				how = zone.Enter
			case inWords[w]:
				how = zone.In
				if start > 1 && stayVerbs[toks[start-2]] {
					how = zone.Stay
				}
			}
			if how != "" {
				start--
			}
		}
		if how == "" {
			continue // a zone's name used as a plain word ("a road sign")
		}
		// The verb of a stay stays in the text ("car parked"): it describes
		// what to look for. "crossing the drive" goes whole: the verb was
		// the preposition.
		u.Zone, u.How = best.name, how
		u.Text = strings.TrimSpace(strings.Join(append(append([]string(nil), toks[:start]...), toks[at+len(best.toks):]...), " "))
		break
	}
	if u.Text == "" {
		u.Text = strings.TrimSpace(text)
	}
	return u
}

// kindOf is the one kind the words name, or 0 for none or several.
func kindOf(toks []string) tsv.Kind {
	var k tsv.Kind
	for _, t := range toks {
		if v, ok := kindWords[t]; ok {
			if k != 0 && k != v {
				return 0
			}
			k = v
		}
	}
	return k
}

func eq(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
