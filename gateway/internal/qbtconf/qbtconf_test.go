package qbtconf

import "testing"

func TestParseAPIKeyForms(t *testing.T) {
	cases := []struct {
		name string
		text string
		want string
	}{
		{"section APIKey", "[WebUI]\nAPIKey=abc123\n", "abc123"},
		{"section WebAPIKey", "[WebUI]\nWebAPIKey=def456\n", "def456"},
		{"section with trailing spaces", "[WebUI]  \nAPIKey=spaced  \n", "spaced"},
		{"space before equals is not a key", "[WebUI]\n  APIKey = nope\n", ""},
		{"legacy APIKey", "[Preferences]\nWebUI\\APIKey=legacy\n", "legacy"},
		{"legacy WebAPIKey", "[Preferences]\nWebUI\\WebAPIKey=legacy2\n", "legacy2"},
		{"missing", "[WebUI]\nPort=8080\n", ""},
		{"empty", "", ""},
		{"crlf", "[WebUI]\r\nAPIKey=withcrlf\r\n", "withcrlf"},
		{"other section first", "[BitTorrent]\nSession\\DefaultSavePath=/x\n[WebUI]\nAPIKey=k\n", "k"},
		{"section wins over legacy", "[WebUI]\nAPIKey=section\n[Preferences]\nWebUI\\APIKey=legacy\n", "section"},
	}
	for _, tc := range cases {
		if got := ParseAPIKey(tc.text); got != tc.want {
			t.Errorf("%s: ParseAPIKey() = %q, want %q", tc.name, got, tc.want)
		}
	}
}
