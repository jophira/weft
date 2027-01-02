package frontmatter

import "testing"

func TestOpens(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"lf", "---\nname: x\n---\nbody\n", true},
		{"crlf", "---\r\nname: x\r\n---\r\n", true},
		{"double cr", "---\r\r\nname: x\n", true},
		{"bare fence", "---", true},
		{"no fence", "# title\n---\n", false},
		{"empty", "", false},
		{"four dashes", "----\n", false},
		{"leading space", " ---\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Opens([]byte(tc.in)); got != tc.want {
				t.Fatalf("Opens(%q) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}
