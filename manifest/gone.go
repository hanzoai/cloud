package manifest

import "strings"

// dead are the addresses that answer 410.
var dead = []string{
	"/v1/resp",
}

// Gone reports whether path is at or under a retired address, in any case.
func Gone(path string) bool {
	path = strings.ToLower(path)
	for _, p := range dead {
		if path == p || strings.HasPrefix(path, p+"/") {
			return true
		}
	}
	return false
}
