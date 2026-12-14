//go:build keychain

package main

import "testing"

func TestKeychainRoundTrip(t *testing.T) {
	want := []byte(`{"access_token":"x y","refresh_token":"z"}`)
	if err := keychainSet("selftest", want); err != nil {
		t.Fatal(err)
	}
	got, err := keychainGet("selftest")
	if err != nil || string(got) != string(want) {
		t.Fatalf("got %q err %v", got, err)
	}
}
