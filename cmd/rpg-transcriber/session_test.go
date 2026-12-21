package main

import (
	"flag"
	"testing"
)

func TestSessionFlags(t *testing.T) {
	for _, tc := range []struct {
		args  []string
		valid bool
	}{
		{nil, false}, {[]string{"--session", "0"}, false},
		{[]string{"--session", "-1"}, false}, {[]string{"--session", "3"}, true},
		{[]string{"--glossary-limit", "0"}, false}, {[]string{"--glossary-limit", "-1"}, false},
		{[]string{"--glossary-limit", "35"}, false},
		{[]string{"--session", "3", "--glossary-limit", "7"}, true},
		{[]string{"--session", "3", "extra"}, false},
	} {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		session, limit := sessionFlags(fs)
		if err := fs.Parse(tc.args); err != nil {
			t.Fatal(err)
		}
		if got := validSessionFlags(fs, *session, *limit); got != tc.valid {
			t.Fatalf("%v got %t", tc.args, got)
		}
	}
}
