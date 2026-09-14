package services

import "testing"

func TestParserBaseURL(t *testing.T) {
	tests := []struct {
		name string
		env  string
		want string
	}{
		{"unset falls back to local development", "", "http://localhost:5001"},
		{"service hostname on a container network", "http://parser:5001", "http://parser:5001"},
		{"trailing slash trimmed so the path joins cleanly", "http://parser:5001/", "http://parser:5001"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("PARSER_URL", tt.env)
			if got := parserBaseURL(); got != tt.want {
				t.Fatalf("parserBaseURL() = %q, want %q", got, tt.want)
			}
		})
	}
}
