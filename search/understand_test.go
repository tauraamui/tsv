package search

import (
	"testing"

	"git.catkin.dev/tauraamui/tsv"
	"git.catkin.dev/tauraamui/tsv/zone"
)

func TestUnderstand(t *testing.T) {
	names := []string{"front door", "main road", "front drive"}
	for _, c := range []struct {
		in   string
		want Understood
	}{
		{"person walking across my drive", Understood{Zone: "front drive", How: zone.Cross, Kind: tsv.KindPerson, Text: "person walking"}},
		{"Person walking across my front drive", Understood{Zone: "front drive", How: zone.Cross, Kind: tsv.KindPerson, Text: "person walking"}},
		{"van parked on the road", Understood{Zone: "main road", How: zone.Stay, Kind: tsv.KindVehicle, Text: "van parked"}},
		{"car pulling onto the drive", Understood{Zone: "front drive", How: zone.Enter, Kind: tsv.KindVehicle, Text: "car pulling"}},
		{"car pulling on to the drive at night", Understood{Zone: "front drive", How: zone.Enter, Kind: tsv.KindVehicle, Text: "car pulling at night"}},
		{"someone came into the drive", Understood{Zone: "front drive", How: zone.Enter, Kind: tsv.KindPerson, Text: "someone"}},
		{"courier at the door with a parcel", Understood{Zone: "front door", How: zone.In, Kind: tsv.KindPerson, Text: "courier with a parcel"}},
		{"man crossing the road", Understood{Zone: "main road", How: zone.Cross, Kind: tsv.KindPerson, Text: "man"}},
		{"cat loitering on the drive", Understood{Zone: "front drive", How: zone.Stay, Kind: tsv.KindAnimal, Text: "cat loitering"}},
		{"someone hanging around the door", Understood{Zone: "front door", How: zone.Stay, Kind: tsv.KindPerson, Text: "someone loitering"}},
		// "front" alone could be the door or the drive: not a zone.
		{"person at the front", Understood{Kind: tsv.KindPerson, Text: "person at the front"}},
		// A zone's word used as a plain word, with no preposition.
		{"road sign", Understood{Text: "road sign"}},
		// Two kinds: no kind filter. Nothing but the zone phrase: keep it all.
		{"man walking a dog", Understood{Text: "man walking a dog"}},
		{"across the drive", Understood{Zone: "front drive", How: zone.Cross, Text: "across the drive"}},
		{"person in a pink top", Understood{Kind: tsv.KindPerson, Text: "person in a pink top"}},
	} {
		if got := Understand(c.in, names); got != c.want {
			t.Errorf("%q:\n got %+v\nwant %+v", c.in, got, c.want)
		}
	}
	if got := Understand("person on the drive", nil); got.Zone != "" {
		t.Errorf("no zones: %+v", got)
	}
}
