package store

import (
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"unicode"
)

// Evidence must round-trip on both Windows and Unix, even when produced
// on a host where device names and case variants are ordinary files.
func portableNames[T any](files map[string]T) error {
	type node struct {
		path string
		dir  bool
	}
	seen := map[string]node{}
	for name := range files {
		if name == "." || !fs.ValidPath(name) || !filepath.IsLocal(name) || strings.ContainsAny(name, "<>:\"\\|?*") || strings.IndexFunc(name, unicode.IsControl) >= 0 {
			return fmt.Errorf("invalid artifact path %q", name)
		}
		parts := strings.Split(name, "/")
		prefix := ""
		for i, part := range parts {
			base, _, _ := strings.Cut(part, ".")
			base = strings.ToUpper(strings.TrimRight(base, " "))
			switch base {
			case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
				return fmt.Errorf("reserved device name %q", part)
			}
			if (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) && len([]rune(base)) == 4 && strings.ContainsRune("123456789¹²³", []rune(base)[3]) {
				return fmt.Errorf("reserved device name %q", part)
			}
			if strings.TrimRight(part, " .") != part {
				return fmt.Errorf("unsafe trailing character in %q", part)
			}
			prefix += "/" + part
			n := node{prefix, i < len(parts)-1}
			key := strings.ToUpper(prefix)
			if prev, ok := seen[key]; ok && prev != n {
				return fmt.Errorf("colliding artifact path %q", name)
			}
			seen[key] = n
		}
	}
	return nil
}
