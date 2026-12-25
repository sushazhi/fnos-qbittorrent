package main

import (
	"encoding/json"
	"testing"
)

func TestParseTrimConvertPath(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"array", `[{"semanticPath":"/共享/downloads"}]`, "/共享/downloads"},
		{"array-empty", `[]`, ""},
		{"wrapped", `{"status":0,"result":[{"semanticPath":"/共享/downloads"}]}`, "/共享/downloads"},
		{"wrapped-bad-status", `{"status":1,"result":[{"semanticPath":"/x"}]}`, ""},
		{"null", `null`, ""},
	}
	for _, c := range cases {
		got, err := parseTrimConvertPath(json.RawMessage(c.raw))
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", c.name, err)
		}
		if got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}
