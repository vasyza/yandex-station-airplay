package audio

import (
	"math"
	"testing"
)

func TestAndroidVolumeConversion(t *testing.T) {
	cases := []struct {
		db  float64
		idx int
	}{
		{-144, 0},
		{-30, 0},
		{-21, 30},
		{-15, 50},
		{-3, 90},
		{0, 100},
	}
	for _, tc := range cases {
		if got := dbToAndroidVolume(tc.db); got != tc.idx {
			t.Fatalf("dbToAndroidVolume(%v) = %d, want %d", tc.db, got, tc.idx)
		}
	}
	if got := androidVolumeToDB(0); got != -144 {
		t.Fatalf("androidVolumeToDB(0) = %v, want -144", got)
	}
	if got := androidVolumeToDB(100); got != 0 {
		t.Fatalf("androidVolumeToDB(100) = %v, want 0", got)
	}
	if got := androidVolumeToDB(30); math.Abs(got-(-21)) > 1e-9 {
		t.Fatalf("androidVolumeToDB(30) = %v, want -21", got)
	}
}

func TestParseAndroidVolumeParcel(t *testing.T) {
	cases := []struct {
		in   string
		want int
		ok   bool
	}{
		{"Result: Parcel(00000000 0000001e   '........')\n", 30, true},
		{"Result: Parcel(00000000 00000000   '........')\n", 0, true},
		{"Result: Parcel(00000000 00000064   '....d...')\n", 100, true},
		{"Result: Parcel(00000000 000000ff   '........')\n", 0, false},
		{"Result: Parcel(fffffff0 0000001e)\n", 0, false},
	}
	for _, tc := range cases {
		got, err := parseAndroidVolumeParcel(tc.in)
		if tc.ok && (err != nil || got != tc.want) {
			t.Fatalf("parse(%q) = (%d, %v), want (%d, nil)", tc.in, got, err, tc.want)
		}
		if !tc.ok && err == nil {
			t.Fatalf("parse(%q) unexpectedly succeeded with %d", tc.in, got)
		}
	}
}
