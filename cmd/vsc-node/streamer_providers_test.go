package main

import "testing"

// H4: a URL listed twice (or differing only in case / trailing slash) is one
// provider; two entries for one server would confirm each other.
func TestStreamerProvidersAreDistinct(t *testing.T) {
	got := streamerProviders([]string{
		"https://api.hive.blog", "https://API.hive.blog/", " https://api.hive.blog ",
		"https://techcoderx.com", "", "https://hive-api.arcange.eu",
	}, "beeab0de")
	if len(got) != 3 {
		t.Fatalf("%d providers, want 3 distinct", len(got))
	}
	if len(streamerProviders([]string{"http://drone:3000"}, "x")) != 1 {
		t.Fatal("one URL must give one provider")
	}
}
