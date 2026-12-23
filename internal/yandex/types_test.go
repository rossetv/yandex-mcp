package yandex

import (
	"slices"
	"testing"
)

func TestPicksAreEqualWhenTheyChooseTheSameThings(t *testing.T) {
	t.Parallel()
	p := Picks{{"2", "a", 1}, {"1", "b", 1}, {"1", "a", 0}, {"1", "b", 1}}
	given := slices.Clone(p)
	if got, want := p.Canonical(), (Picks{{"1", "b", 2}, {"2", "a", 1}}); !slices.Equal(got, want) || !slices.Equal(p, given) {
		t.Fatalf("canonical = %v, given now %v", got, p)
	}
	for _, tc := range []struct {
		a, b Picks
		want bool
	}{
		{p, Picks{{"1", "b", 2}, {"2", "a", 1}}, true},
		{nil, Picks{{"1", "a", 0}}, true},
		{p, Picks{{"1", "b", 1}, {"2", "a", 1}}, false},
		{Picks{{"1", "a", 1}}, Picks{{"2", "a", 1}}, false},
	} {
		if tc.a.Equal(tc.b) != tc.want {
			t.Errorf("%v equal %v: want %v", tc.a, tc.b, tc.want)
		}
	}
}
