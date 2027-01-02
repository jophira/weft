package merge

import "path/filepath"

// IsPluginDir reports whether path is skills/<namespace>/.claude-plugin, the
// one hidden directory weft delivers, because Claude Code reads the namespace
// of the skills beside it from there.
func IsPluginDir(path string) bool {
	return filepath.Base(path) == ".claude-plugin" &&
		filepath.Base(filepath.Dir(filepath.Dir(path))) == "skills"
}
