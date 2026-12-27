package leaderboard

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
)

// What the deployment's cache keeps comes back whole: a field a pod dropped on the
// way would be a board that differs by which pod answered.
func TestTheBoardsSurviveTheCache(t *testing.T) {
	l := &line{scored: 1, at: map[string]int{"acme": 0, "zed": 1}, ranked: []entry{
		{org: "acme", src: client.Sources{Tokens: 9}, points: 40, since: time.Unix(1750000000, 0).UTC()},
		{org: "zed"},
	}}
	g := &galaxyRead{points: []int{40, 0}, masks: []string{"ac•••me", "ze•••ed"}, at: l.at, view: GalaxyView{
		Available: true, Center: GalaxyCenter{Tokens24h: 9, ActiveOrgs24h: 1}, Bands: []string{"Photon"},
		Stars: GalaxyStars{ID: []string{"a", "b"}, Size: []int{6, 0}, Band: []int{1, 0}, Sponsor: []string{"", "a"}},
	}}
	var l2 line
	var g2 galaxyRead
	for _, c := range []struct{ in, out any }{{l, &l2}, {g, &g2}} {
		b, err := json.Marshal(c.in)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(b, c.out); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(c.in, c.out) {
			t.Errorf("kept %+v\n came back %+v", c.in, c.out)
		}
	}
}
