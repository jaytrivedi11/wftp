package fsserver

import "testing"

func TestRelConfinesPaths(t *testing.T) {
	cases := map[string]string{
		"/":                  ".",
		"":                   ".",
		"/a/b":               "a/b",
		"a/../../etc/passwd": "etc/passwd",
		"/../../x":           "x",
		"/a/./b/":            "a/b",
	}
	for in, want := range cases {
		if got := rel(in); got != want {
			t.Errorf("rel(%q)=%q want %q", in, got, want)
		}
	}
}
