package pairing

import "testing"

func TestCodes(t *testing.T) {
	seen := map[string]bool{}
	for range 100 {
		c := NewCode()
		if _, _, err := split(c); err != nil || seen[c] {
			t.Fatal(c, err)
		}
		seen[c] = true
	}
	room, pw, err := split(" kf7q m2xd ")
	if err != nil || room != "KF7Q" || pw != "M2XD" {
		t.Fatal(room, pw, err)
	}
	for _, bad := range []string{"", "KF7Q", "KF7Q-M2X0", "KF7Q-M2XDD"} {
		if _, _, err := split(bad); err == nil {
			t.Error("accepted", bad)
		}
	}
}
