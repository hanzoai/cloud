package network

import "strings"

// replaceToken substitutes the {token} placeholder in a zrok URL template.
func share_replaceToken(template, token string) string {
	return strings.ReplaceAll(template, "{token}", token)
}
