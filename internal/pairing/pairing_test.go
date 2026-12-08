package pairing

import (
	"reflect"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	want := Info{Name: "Office Mac", Signal: "wss://s.example", ID: "mac-1a2b", Secret: "s3", STUN: []string{"stun:x:1"}}
	got, err := Decode("  " + Encode(want) + "\n")
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestRejectsBadCodes(t *testing.T) {
	for _, code := range []string{"", "hello", Prefix, Prefix + "!!!", Encode(Info{ID: "only-id"})} {
		if _, err := Decode(code); err == nil {
			t.Errorf("accepted %q", code)
		}
	}
}
