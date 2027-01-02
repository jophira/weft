// Package frontmatter detects a leading `---` fenced YAML block.
package frontmatter

import (
	"bytes"
	"strings"
)

// Opens reports whether data's first line, ignoring trailing carriage returns,
// is the `---` fence.
func Opens(data []byte) bool {
	first, _, _ := bytes.Cut(data, []byte("\n"))
	return strings.TrimRight(string(first), "\r") == "---"
}
